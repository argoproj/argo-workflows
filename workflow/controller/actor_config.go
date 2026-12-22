package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate"
)

// newActorRuntime builds the actor runtime the `actors` configuration
// describes. Tests replace it.
var newActorRuntime = func(cfg *config.ActorsConfig) (actors.Runtime, error) {
	rt, err := substrate.New(cfg)
	if err != nil {
		// Not a non-nil interface holding a nil *substrate.Runtime.
		return nil, err
	}
	return rt, nil
}

// actorRuntimeCloseDelay is how long a runtime that a configuration reload
// replaced stays open, for the operations that started with it. Tests
// shorten it.
var actorRuntimeCloseDelay = 2 * time.Minute

// actorsConfigState is the `actors` configuration the controller last
// applied.
type actorsConfigState struct {
	// applied is the configuration, serialized, with its executor image
	// defaulted.
	applied string
	// set says whether a configuration was applied: applied is "null" for
	// none.
	set bool
}

// configureActors applies the `actors` key of the configuration: it builds
// the runtime that actor steps run with and sets it, or sets none without
// the key. It calls no Agent Substrate API: the runtime connects on first
// use, so an unreachable Agent Substrate never stops the controller
// starting. An unchanged configuration keeps the runtime, so a reload of
// another key keeps its connection. A replaced runtime is closed once the
// operations that started with it are done.
//
// A configuration that cannot be used is an error, which stops the
// controller, at start and on a reload, as a persistence configuration
// that cannot be used does.
func (wfc *WorkflowController) configureActors(ctx context.Context) error {
	// Without actors.substrate.executorImage, actors use the controller's
	// executor image, which must then be pinned by digest too.
	cfg := wfc.Config.Actors.WithExecutorImage(wfc.executorImage())
	serialized, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("actors: %w", err)
	}
	state := &wfc.actorsConfig
	if state.set && string(serialized) == state.applied {
		return nil
	}
	if err = cfg.Validate(); err != nil {
		return fmt.Errorf("invalid actors configuration: %w", err)
	}
	var rt actors.Runtime
	if cfg != nil {
		if rt, err = newActorRuntime(cfg); err != nil {
			return fmt.Errorf("invalid actors configuration: %w", err)
		}
	}
	wfc.actorRuntime.mu.RLock()
	old := wfc.actorRuntime.runtime
	wfc.actorRuntime.mu.RUnlock()
	wfc.SetActorRuntime(ctx, rt, ActorSettings{Config: cfg})
	closeActorRuntimeLater(ctx, old)
	state.applied, state.set = string(serialized), true

	logger := logging.RequireLoggerFromContext(ctx)
	if cfg != nil {
		logger.WithField("address", cfg.Substrate.Address).Info(ctx, "Actor templates are available")
	} else {
		logger.Info(ctx, "Actor templates are not available: actors.substrate is not set")
	}
	return nil
}

// dropActorTemplateDefaults drops templateDefaults.actor from the
// configuration's workflowDefaults, with an Error log and a Warning event
// on the controller's ConfigMap: an actor template's fields are set on the
// template. The rest of workflowDefaults applies.
func (wfc *WorkflowController) dropActorTemplateDefaults(ctx context.Context) {
	wf := wfc.Config.WorkflowDefaults
	if wf == nil || wf.Spec.TemplateDefaults == nil || wf.Spec.TemplateDefaults.Actor == nil {
		return
	}
	wf.Spec.TemplateDefaults.Actor = nil
	const message = "workflowDefaults.spec.templateDefaults.actor is not supported and is ignored: an actor template's fields are set on the template"
	logging.RequireLoggerFromContext(ctx).Error(ctx, message)
	if wfc.eventRecorderManager == nil || wfc.configController == nil {
		return
	}
	cm := &apiv1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: wfc.configController.GetName(), Namespace: wfc.configController.GetNamespace()}}
	wfc.eventRecorderManager.Get(ctx, cm.Namespace).Event(cm, apiv1.EventTypeWarning, "InvalidWorkflowDefaults", message)
}

// withoutActorTemplateDefaults is defaults without templateDefaults.actor,
// which is not supported: dropActorTemplateDefaults drops the controller's
// at configuration load, and this drops a namespace's, from merged defaults.
// It changes a copy, as defaults may be the controller's configuration or a
// cached object.
func withoutActorTemplateDefaults(defaults *wfv1.Workflow) *wfv1.Workflow {
	if defaults == nil || defaults.Spec.TemplateDefaults == nil || defaults.Spec.TemplateDefaults.Actor == nil {
		return defaults
	}
	defaults = defaults.DeepCopy()
	defaults.Spec.TemplateDefaults.Actor = nil
	return defaults
}

// closeActorRuntimeLater closes rt, if it can be closed, after
// actorRuntimeCloseDelay.
func closeActorRuntimeLater(ctx context.Context, rt actors.Runtime) {
	closer, ok := rt.(io.Closer)
	if !ok {
		return
	}
	time.AfterFunc(actorRuntimeCloseDelay, func() {
		if err := closer.Close(); err != nil {
			logging.RequireLoggerFromContext(ctx).WithError(err).Warn(ctx, "Failed to close the replaced actor runtime")
		}
	})
}
