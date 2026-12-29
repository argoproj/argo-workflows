package common

import (
	"encoding/json"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// ActorTaskRecord is what argo-agent records, as JSON, in the
// AnnotationKeyActorTask annotation of a task result when it hands the task
// to an actor. With it argo-agent can take the task's final result once the
// controller has taken the task out of the task set, and the controller can
// tell which actor a result is from.
type ActorTaskRecord struct {
	// ActorName is the actor the task was handed to.
	ActorName string `json:"actorName"`
	// Template has only the template's outputs and archive location, which
	// the result's outputs are checked against.
	Template wfv1.Template `json:"template"`
}

// ActorTaskRecordOf is the record on result, if it has one.
func ActorTaskRecordOf(result *wfv1.WorkflowTaskResult) (ActorTaskRecord, bool) {
	var record ActorTaskRecord
	err := json.Unmarshal([]byte(result.Annotations[AnnotationKeyActorTask]), &record)
	return record, err == nil
}
