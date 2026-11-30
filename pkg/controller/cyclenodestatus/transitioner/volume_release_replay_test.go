package transitioner

import (
	"context"
	"testing"
	"time"

	v1 "github.com/atlassian-labs/cyclops/pkg/apis/atlassian/v1"
	"github.com/atlassian-labs/cyclops/pkg/controller"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Replay a drain that completes while three EBS volumes are still mounted.
// The fixture controls when the mounts and attachments clear.
func TestPostDrainVolumeReleaseReplay(t *testing.T) {
	ctx := context.Background()
	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "old-node"},
		Spec:       corev1.NodeSpec{Unschedulable: true, ProviderID: "aws:///us-west-2a/i-old"},
	}
	oldObjects := []runtime.Object{oldNode}
	volumes := []string{"data", "raft", "rocksdb"}
	for _, volume := range volumes {
		oldNode.Status.VolumesInUse = append(oldNode.Status.VolumesInUse,
			corev1.UniqueVolumeName("kubernetes.io/csi/ebs.csi.aws.com^vol-"+volume))
		pv := "pv-" + volume
		oldObjects = append(oldObjects, &storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "old-" + volume},
			Spec: storagev1.VolumeAttachmentSpec{
				NodeName: oldNode.Name, Attacher: ebsCSIDriver,
				Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv},
			},
			Status: storagev1.VolumeAttachmentStatus{Attached: true},
		})
	}
	raw := kubernetesfake.NewSimpleClientset(oldObjects...)
	deadline := metav1.NewTime(time.Now().Add(time.Hour))
	child := &v1.CycleNodeStatus{
		ObjectMeta: metav1.ObjectMeta{Name: "volume-release-replay", Namespace: "kube-system"},
		Status: v1.CycleNodeStatusStatus{
			Phase:            v1.CycleNodeStatusDrainingPods,
			CurrentNode:      v1.CycleNodeRequestNode{Name: oldNode.Name, ProviderID: oldNode.Spec.ProviderID},
			TimeoutTimestamp: &deadline,
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(child, oldNode).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(obj client.Object) []string {
			return []string{obj.(*corev1.Pod).Spec.NodeName}
		}).Build()
	rm := &controller.ResourceManager{Client: kube, RawClient: raw}
	options := Options{WaitForEBSVolumeRelease: true, DrainingPodsRequeue: time.Second}
	source := raw.CoreV1().Nodes()
	attachments := raw.StorageV1().VolumeAttachments()
	nodeDeleted := false
	tick := func() {
		t.Helper()
		if nodeDeleted {
			return // The replay ends controller execution before the cloud termination call.
		}
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(child), child))
		_, err := NewCycleNodeStatusTransitioner(child, rm, options).Run()
		require.NoError(t, err)
	}
	observe := func(replayTime, event string, wantDeleted bool) {
		t.Helper()
		err := kube.Get(ctx, client.ObjectKeyFromObject(oldNode), &corev1.Node{})
		if !apierrors.IsNotFound(err) {
			require.NoError(t, err)
		}
		nodeDeleted = apierrors.IsNotFound(err)
		nodeReport, err := source.Get(ctx, oldNode.Name, metav1.GetOptions{})
		require.NoError(t, err)
		attachmentList, err := attachments.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		var oldAttachments int
		for _, attachment := range attachmentList.Items {
			if attachment.Spec.NodeName == oldNode.Name {
				oldAttachments++
			}
		}
		t.Logf("replay %s %s | in-use mounts=%d old attachments=%d source Node deleted=%t phase=%s",
			replayTime, event, len(nodeReport.Status.VolumesInUse), oldAttachments, nodeDeleted, child.Status.Phase)
		if nodeDeleted && !wantDeleted {
			t.Errorf("source Node deleted before release at %s", event)
		}
		if wantDeleted {
			require.True(t, nodeDeleted, "source Node should be deleted after release")
		}
	}

	// Fixture times show the order of events without waiting between reconciles.
	tick() // DrainPods sees the evicted pod is gone.
	tick() // Original Cyclops deletes the Node here with all three volumes still in use.
	observe("+00m00s", "first post-drain reconciliation", false)

	report, err := source.Get(ctx, oldNode.Name, metav1.GetOptions{})
	require.NoError(t, err)
	report.Status.VolumesInUse = nil
	_, err = source.UpdateStatus(ctx, report, metav1.UpdateOptions{})
	require.NoError(t, err)
	tick()
	observe("+05m56s", "injected mount clearance", false)

	for _, volume := range volumes {
		require.NoError(t, attachments.Delete(ctx, "old-"+volume, metav1.DeleteOptions{}))
		pv := "pv-" + volume
		_, err = attachments.Create(ctx, &storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "new-" + volume},
			Spec: storagev1.VolumeAttachmentSpec{
				NodeName: "new-node", Attacher: ebsCSIDriver,
				Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv},
			},
			Status: storagev1.VolumeAttachmentStatus{Attached: true},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		tick()
		observe("+05m56s", "released "+volume+" attachment", false)
	}

	if !nodeDeleted {
		require.Equal(t, v1.CycleNodeStatusDeletingNode, child.Status.Phase)
	}
	tick()
	observe("+05m56s", "reconciled after final release", true)
	require.Equal(t, v1.CycleNodeStatusTerminatingNode, child.Status.Phase)
}
