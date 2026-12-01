package transitioner

import (
	"fmt"
	"time"

	v1 "github.com/atlassian-labs/cyclops/pkg/apis/atlassian/v1"
	"github.com/atlassian-labs/cyclops/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type transitionFunc func() (reconcile.Result, error)

// CycleNodeStatusTransitioner takes a cycleNodeStatus and attempts to transition it to the next phase
type CycleNodeStatusTransitioner struct {
	cycleNodeStatus *v1.CycleNodeStatus
	rm              *controller.ResourceManager
	options         Options
}

// NewCycleNodeStatusTransitioner returns a new cycleNodeStatus transitioner.
func NewCycleNodeStatusTransitioner(
	cycleNodeStatus *v1.CycleNodeStatus,
	rm *controller.ResourceManager,
	options Options,
) *CycleNodeStatusTransitioner {
	return &CycleNodeStatusTransitioner{
		cycleNodeStatus: cycleNodeStatus,
		rm:              rm,
		options:         options,
	}
}

// Options stores configurable options for the CycleNodeStatusTransitioner.
//
// All fields are required to be set by the caller. The cyclops manager
// (cmd/manager/main.go) provides defaults via kingpin CLI flags; tests
// construct Options directly with whatever values they need.
type Options struct {
	// DefaultCNScyclingExpiry controls how long until the CycleNodeStatus will timeout
	DefaultCNScyclingExpiry time.Duration
	// UnhealthyPodTerminationThreshold controls how long we tolerate a pod being unhealthy and holding up the
	// CycleNodeStatus before forcibly removing it
	UnhealthyPodTerminationThreshold time.Duration

	// TransitionDuration is the RequeueAfter used when moving the CNS
	// between phases.
	TransitionDuration time.Duration

	// WaitingPodsRequeue is the RequeueAfter used while waiting for pods
	// on the cycling node to finish naturally (Method=Wait).
	WaitingPodsRequeue time.Duration

	// RemovingLabelsPodsRequeue is the RequeueAfter used while removing
	// labels from pods on the cycling node.
	RemovingLabelsPodsRequeue time.Duration

	// DrainingRetryRequeue is the RequeueAfter used after the apiserver
	// returns 429 TooManyRequests (typically PDB-blocked) during drain.
	DrainingRetryRequeue time.Duration

	// DrainingPodsRequeue is the RequeueAfter used while waiting for the
	// in-flight drain to finish.
	DrainingPodsRequeue time.Duration

	// WaitForEBSVolumeRelease enables the post-drain EBS CSI volume check.
	WaitForEBSVolumeRelease bool
}

// Run runs the CycleNodeStatusTransitioner and returns a reconcile result and an error
func (t *CycleNodeStatusTransitioner) Run() (reconcile.Result, error) {
	t.rm.Logger.Info("Transitioning cycleNodeStatus")

	// Locate the transition func for the phase
	transitionFuncs := t.transitionFuncs()
	tFunc, ok := transitionFuncs[t.cycleNodeStatus.Status.Phase]
	if !ok {
		err := fmt.Errorf("transition function not found for phase: %s", t.cycleNodeStatus.Status.Phase)
		t.rm.Logger.Error(err, "Unable to process cycleNodeStatus")
		return reconcile.Result{}, err
	}

	// Transition the cycleNodeStatus
	result, err := tFunc()
	if err != nil {
		t.rm.Logger.Error(err, "Error transitioning cycleNodeStatus")
	} else {
		t.rm.Logger.Info("Finished transitioning cycleNodeStatus", "requeue", result.Requeue, "requeue_after", result.RequeueAfter)
	}

	return result, err
}

func (t *CycleNodeStatusTransitioner) transitionFuncs() map[v1.CycleNodeStatusPhase]transitionFunc {
	return map[v1.CycleNodeStatusPhase]transitionFunc{
		v1.CycleNodeStatusUndefined:               t.transitionUndefined,
		v1.CycleNodeStatusPending:                 t.transitionPending,
		v1.CycleNodeStatusWaitingPods:             t.transitionWaitingPods,
		v1.CycleNodeStatusRemovingLabelsFromPods:  t.transitionRemovingLabelsFromPods,
		v1.CycleNodeStatusDrainingPods:            t.transitionDraining,
		v1.CycleNodeStatusWaitingForVolumeRelease: t.transitionWaitingForVolumeRelease,
		v1.CycleNodeStatusDeletingNode:            t.transitionDeleting,
		v1.CycleNodeStatusTerminatingNode:         t.transitionTerminating,
		v1.CycleNodeStatusFailed:                  t.transitionFailed,
		v1.CycleNodeStatusSuccessful:              t.transitionSuccessful,
	}
}
