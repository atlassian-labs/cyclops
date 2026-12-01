package transitioner

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/atlassian-labs/cyclops/pkg/apis/atlassian/v1"
	"github.com/atlassian-labs/cyclops/pkg/controller"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPostDrainEBSVolumeRelease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mounted   bool
		attached  bool
		expired   bool
		listError bool
	}{
		{name: "source mount and attachment remain", mounted: true, attached: true},
		{name: "source attachment remains after unmount", attached: true},
		{name: "mount remains after attachment record disappears", mounted: true},
		{name: "replacement attachment is allowed"},
		{name: "deadline keeps source blocked after restart", attached: true, expired: true},
		{name: "attachment lookup error cannot allow deletion", listError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "old"},
				Spec:       corev1.NodeSpec{Unschedulable: true, ProviderID: "aws:///eu-west-2b/i-old"},
			}
			if tc.mounted {
				node.Status.VolumesInUse = []corev1.UniqueVolumeName{"kubernetes.io/csi/ebs.csi.aws.com^vol-data"}
			}
			attachment := &storagev1.VolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "csi-fixture"},
				Spec:       storagev1.VolumeAttachmentSpec{Attacher: ebsCSIDriver, NodeName: "replacement"},
			}
			if tc.attached {
				attachment.Spec.NodeName = node.Name
			}
			raw := kubernetesfake.NewSimpleClientset(node, attachment)
			if tc.listError {
				raw.PrependReactor("list", "volumeattachments", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("attachment API unavailable")
				})
			}

			deadline := metav1.NewTime(time.Now().Add(time.Minute))
			if tc.expired {
				deadline = metav1.NewTime(time.Now().Add(-time.Minute))
			}
			child := &v1.CycleNodeStatus{
				ObjectMeta: metav1.ObjectMeta{Name: "cycle", Namespace: "kube-system"},
				Status: v1.CycleNodeStatusStatus{
					CurrentNode:      v1.CycleNodeRequestNode{Name: node.Name, ProviderID: node.Spec.ProviderID},
					Phase:            v1.CycleNodeStatusDrainingPods,
					TimeoutTimestamp: &deadline,
					Message:          "earlier warning",
				},
			}
			scheme := runtime.NewScheme()
			require.NoError(t, v1.SchemeBuilder.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(child).
				WithIndex(&corev1.Pod{}, "spec.nodeName", func(obj client.Object) []string {
					return []string{obj.(*corev1.Pod).Spec.NodeName}
				}).Build()
			rm := &controller.ResourceManager{Client: kube, RawClient: raw, Recorder: record.NewFakeRecorder(20)}
			options := Options{WaitForEBSVolumeRelease: true, DrainingPodsRequeue: time.Second}
			run := func() error {
				// Fetch persisted state and reconstruct the reconciler every time.
				require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(child), child))
				_, err := NewCycleNodeStatusTransitioner(child, rm, options).Run()
				return err
			}
			require.NoError(t, run())
			require.Equal(t, v1.CycleNodeStatusWaitingForVolumeRelease, child.Status.Phase)
			if tc.listError {
				require.ErrorContains(t, run(), "attachment API unavailable")
				require.Equal(t, v1.CycleNodeStatusWaitingForVolumeRelease, child.Status.Phase)
				return
			}
			require.NoError(t, run())
			if tc.mounted || tc.attached || tc.expired {
				require.Equal(t, v1.CycleNodeStatusWaitingForVolumeRelease, child.Status.Phase)
				node.Status.VolumesInUse = nil
				_, err := raw.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, raw.StorageV1().VolumeAttachments().Delete(ctx, attachment.Name, metav1.DeleteOptions{}))
				require.NoError(t, run())
			}
			if tc.expired {
				require.Equal(t, v1.CycleNodeStatusWaitingForVolumeRelease, child.Status.Phase)
				require.Contains(t, child.Status.Message, "leaving the source node cordoned")
			} else {
				require.Equal(t, v1.CycleNodeStatusDeletingNode, child.Status.Phase)
			}
		})
	}
}

func TestDeletingNodeRechecksSourceIdentity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		providerID string
		cordoned   bool
	}{
		{name: "node was uncordoned", providerID: "aws:///region/i-old"},
		{name: "node was replaced", providerID: "aws:///region/i-new", cordoned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "old"},
				Spec: corev1.NodeSpec{
					ProviderID:    tc.providerID,
					Unschedulable: tc.cordoned,
				},
			}
			child := &v1.CycleNodeStatus{
				Status: v1.CycleNodeStatusStatus{
					Phase:       v1.CycleNodeStatusDeletingNode,
					CurrentNode: v1.CycleNodeRequestNode{Name: node.Name, ProviderID: "aws:///region/i-old"},
				},
			}
			raw := kubernetesfake.NewSimpleClientset(node)
			transition := NewCycleNodeStatusTransitioner(child, &controller.ResourceManager{RawClient: raw},
				Options{WaitForEBSVolumeRelease: true})
			_, err := transition.Run()
			require.ErrorContains(t, err, "volume release cannot be verified")
			_, err = raw.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, v1.CycleNodeStatusDeletingNode, child.Status.Phase)
		})
	}
}
