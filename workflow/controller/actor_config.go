package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// newActorRuntime builds the actor runtime the `actors` configuration
// describes. Tests replace it.
var newActorRuntime = func(cfg *config.ActorsConfig) (actors.Runtime, error) {
	rt, err := substrate.New(cfg)
	if err != nil {
		return nil, err
	}
	return rt, nil
}

// actorRuntimeCloseDelay is how long a runtime that a configuration reload
// replaced stays open, for the operations that started with it.
var actorRuntimeCloseDelay = 2 * time.Minute

// actorsConfigState is the `actors` configuration the controller last
// applied, and what validation knows of the runtime it gave.
type actorsConfigState struct {
	// applied is the configuration, serialized; empty before the first.
	applied string
	info    *validate.ActorRuntimeInfo
}

// configureActors applies the `actors` key of the configuration: it makes
// the runtime that actor steps run with, sets it with its settings, and
// returns what validation knows of it. It calls no Agent Substrate API: the
// runtime connects on first use, so an unreachable Agent Substrate never
// stops the controller starting. An unchanged configuration keeps the
// runtime, so a reload of another key keeps its connection and caches. A
// replaced runtime is closed once the operations that started with it are
// done.
//
// A configuration that cannot be used never stops the controller. At
// start-up it leaves actor templates unavailable, and validation gives the
// reason. On a reload it keeps the last good runtime, and the configuration
// it was built from, so running actor steps continue; each such reload logs
// an Error and records a Warning event on the controller's ConfigMap.
func (wfc *WorkflowController) configureActors(ctx context.Context) *validate.ActorRuntimeInfo {
	logger := logging.RequireLoggerFromContext(ctx)
	// Without actors.substrate.executorImage, actors use the controller's
	// executor image, which must then be pinned by digest too.
	cfg := wfc.Config.Actors.WithExecutorImage(wfc.executorImage())
	serialized, err := json.Marshal(cfg)
	if err != nil {
		// Cannot happen: the configuration was parsed from JSON.
		serialized = nil
	}
	state := &wfc.actorsConfig
	if state.info != nil && serialized != nil && string(serialized) == state.applied {
		return state.info
	}

	info := validate.ActorRuntimeFromConfig(cfg)
	var rt actors.Runtime
	if info.Configured {
		if rt, err = newActorRuntime(cfg); err != nil {
			info = &validate.ActorRuntimeInfo{Reason: err.Error()}
		}
	}
	if info.Reason != "" && state.info != nil && state.info.Configured {
		// Keep the last good runtime. applied is left as it was, so every
		// reload of the invalid configuration reports it again.
		message := "The actors configuration cannot be used, keeping the last good one: " + info.Reason
		logger.WithError(errors.New(info.Reason)).Error(ctx, "The actors configuration cannot be used, keeping the last good one")
		wfc.recordConfigWarning(ctx, "InvalidActorsConfig", message)
		return state.info
	}
	old := wfc.actorRuntime.get()
	settings := actorSettingsFromConfig(cfg)
	settings.config = cfg
	wfc.SetActorRuntime(ctx, rt, settings)
	closeActorRuntimeLater(ctx, old)
	state.applied, state.info = string(serialized), info

	switch {
	case info.Reason != "":
		logger.WithError(errors.New(info.Reason)).Error(ctx, "Actor templates are not available: the actors configuration cannot be used")
		wfc.recordConfigWarning(ctx, "InvalidActorsConfig", "Actor templates are not available: the actors configuration cannot be used: "+info.Reason)
	case info.Configured:
		logger.WithField("address", cfg.Substrate.Address).Info(ctx, "Actor templates are available")
	default:
		logger.Info(ctx, "Actor templates are not available: actors.substrate is not set")
	}
	return info
}

// dropActorTemplateDefaults drops templateDefaults.actor from the
// configuration's workflowDefaults, with an Error log and a Warning event
// on the controller's ConfigMap: an actor template's fields are set on the
// template. The rest of workflowDefaults applies, and the actors
// configuration is unaffected.
func (wfc *WorkflowController) dropActorTemplateDefaults(ctx context.Context) {
	wf := wfc.Config.WorkflowDefaults
	if wf == nil || wf.Spec.TemplateDefaults == nil || wf.Spec.TemplateDefaults.Actor == nil {
		return
	}
	wf.Spec.TemplateDefaults.Actor = nil
	const message = "workflowDefaults.spec.templateDefaults.actor is not supported and is ignored: an actor template's fields are set on the template"
	logging.RequireLoggerFromContext(ctx).Error(ctx, message)
	wfc.recordConfigWarning(ctx, "InvalidWorkflowDefaults", message)
}

// recordConfigWarning records a Warning event on the controller's ConfigMap.
func (wfc *WorkflowController) recordConfigWarning(ctx context.Context, reason, message string) {
	if wfc.eventRecorderManager == nil || wfc.configController == nil {
		return
	}
	cm := &apiv1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: wfc.configController.GetName(), Namespace: wfc.configController.GetNamespace()}}
	wfc.eventRecorderManager.Get(ctx, cm.Namespace).Event(cm, apiv1.EventTypeWarning, reason, message)
}

// actorSettingsFromConfig returns the settings the `actors` configuration
// gives.
func actorSettingsFromConfig(cfg *config.ActorsConfig) ActorSettings {
	var substrate *config.SubstrateConfig
	if cfg != nil {
		substrate = cfg.Substrate
	}
	return ActorSettings{SignedURLLifetime: cfg.GetSignedURLLifetime(), callTimeout: substrate.GetCallTimeout()}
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
