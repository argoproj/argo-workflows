package validate

import (
	"encoding/json"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	jsonutil "github.com/argoproj/argo-workflows/v4/util/json"
)

// StrictActorTemplates decodes each actor template of wf, a Workflow,
// WorkflowTemplate or ClusterWorkflowTemplate as the API server stored it,
// strictly, and refuses an unknown field. The
// minimal CRDs keep unknown fields, so a field a later version adds to actor
// templates or their retryStrategy would otherwise be stored, ignored, and
// change meaning after an upgrade. argo submit and argo lint already decode
// strictly; this covers kubectl create and kubectl apply. spec.actorGC is
// decoded strictly too. Other templates are not checked.
// Beta. See https://github.com/argoproj/argo-workflows/issues/17931
func StrictActorTemplates(wf map[string]any) error {
	spec, _ := wf["spec"].(map[string]any)
	if gc, ok := spec["actorGC"]; ok && gc != nil {
		var actorGC wfv1.ActorGC
		if err := decodeStrict(gc, &actorGC); err != nil {
			return errors.Errorf(errors.CodeBadRequest, "spec.actorGC: %v", err)
		}
	}
	templates, _ := spec["templates"].([]any)
	for _, t := range templates {
		m, ok := t.(map[string]any)
		if !ok || m["actor"] == nil {
			continue
		}
		var tmpl wfv1.Template
		if err := decodeStrict(m, &tmpl); err != nil {
			return errors.Errorf(errors.CodeBadRequest, "templates.%v: %v", m["name"], err)
		}
	}
	return nil
}

// decodeStrict decodes v, an unstructured value, into out, refusing unknown
// fields.
func decodeStrict(v any, out any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return errors.InternalWrapError(err)
	}
	return jsonutil.UnmarshalStrict(data, out)
}
