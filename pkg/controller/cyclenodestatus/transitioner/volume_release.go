package transitioner

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/atlassian-labs/cyclops/pkg/apis/atlassian/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const ebsCSIDriver = "ebs.csi.aws.com"
const volumeReleaseBlockedMessage = "volume release deadline reached; leaving the source node cordoned"

func (t *CycleNodeStatusTransitioner) verifySourceNode() (*corev1.Node, error) {
	ctx := context.TODO()
	source := t.cycleNodeStatus.Status.CurrentNode
	node, err := t.rm.RawClient.CoreV1().Nodes().Get(ctx, source.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if source.ProviderID == "" || node.Spec.ProviderID != source.ProviderID || node.DeletionTimestamp != nil || !node.Spec.Unschedulable {
		return nil, fmt.Errorf("volume release cannot be verified for source node %s", source.Name)
	}
	return node, nil
}

func (t *CycleNodeStatusTransitioner) transitionWaitingForVolumeRelease() (reconcile.Result, error) {
	if t.cycleNodeStatus.Status.TimeoutTimestamp == nil || t.timedOut() {
		return t.blockVolumeRelease()
	}

	ctx := context.TODO()
	source := t.cycleNodeStatus.Status.CurrentNode
	node, err := t.verifySourceNode()
	if err != nil {
		return reconcile.Result{}, err
	}

	wait := reconcile.Result{RequeueAfter: t.options.DrainingPodsRequeue}
	for _, volume := range node.Status.VolumesInUse {
		if strings.HasPrefix(string(volume), "kubernetes.io/csi/"+ebsCSIDriver+"^") {
			return wait, nil
		}
	}

	attachments, err := t.rm.RawClient.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return reconcile.Result{}, err
	}
	for _, attachment := range attachments.Items {
		if attachment.Spec.Attacher == ebsCSIDriver && attachment.Spec.NodeName == source.Name {
			return wait, nil
		}
	}

	if t.timedOut() {
		return t.blockVolumeRelease()
	}
	return t.transitionObject(v1.CycleNodeStatusDeletingNode)
}

func (t *CycleNodeStatusTransitioner) blockVolumeRelease() (reconcile.Result, error) {
	// A Failed child hands control to parent healing, which can uncordon
	// the source node while its volumes are still in use.
	if t.cycleNodeStatus.Status.Message == volumeReleaseBlockedMessage {
		return reconcile.Result{}, nil
	}
	t.cycleNodeStatus.Status.Message = volumeReleaseBlockedMessage
	t.rm.LogWarningEvent(t.cycleNodeStatus, "VolumeReleaseBlocked", "%s", t.cycleNodeStatus.Status.Message)
	return reconcile.Result{}, t.rm.UpdateObject(t.cycleNodeStatus)
}
