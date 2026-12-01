package transitioner

import (
	"context"
	"testing"

	v1 "github.com/atlassian-labs/cyclops/pkg/apis/atlassian/v1"
	"github.com/atlassian-labs/cyclops/pkg/controller"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestWaitingForVolumeReleaseOccupiesTheSingleCycleSlot(t *testing.T) {
	request := &v1.CycleNodeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "cycle", Namespace: "kube-system"},
		Spec:       v1.CycleNodeRequestSpec{CycleSettings: v1.CycleSettings{Concurrency: 1}},
		Status: v1.CycleNodeRequestStatus{
			Phase:          v1.CycleNodeRequestWaitingTermination,
			NodesAvailable: []v1.CycleNodeRequestNode{{Name: "second-node"}},
		},
	}
	child := &v1.CycleNodeStatus{
		ObjectMeta: metav1.ObjectMeta{
			Name: "first-node", Namespace: request.Namespace, Labels: map[string]string{"name": request.Name},
		},
		Status: v1.CycleNodeStatusStatus{
			Phase:   v1.CycleNodeStatusWaitingForVolumeRelease,
			Message: "volume release deadline reached",
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.SchemeBuilder.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(request, child).Build()
	transitioner := &CycleNodeRequestTransitioner{
		cycleNodeRequest: request, rm: &controller.ResourceManager{Client: kube},
	}
	_, err := transitioner.transitionWaitingTermination()
	require.NoError(t, err)
	require.Equal(t, v1.CycleNodeRequestWaitingTermination, request.Status.Phase)
	require.EqualValues(t, 1, request.Status.ActiveChildren)
	require.Len(t, request.Status.NodesAvailable, 1)
	children := &v1.CycleNodeStatusList{}
	require.NoError(t, kube.List(context.Background(), children))
	require.Len(t, children.Items, 1)
}
