package actors

import (
	"cmp"

	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// PoolOf is the worker pool an actor step's new actor runs on: its
// template's workflows.argoproj.io/actor-pool annotation, else its
// workflow's, or "" for the namespace's default.
func PoolOf(workflowAnnotations, templateAnnotations map[string]string) string {
	return cmp.Or(templateAnnotations[common.AnnotationKeyActorPool], workflowAnnotations[common.AnnotationKeyActorPool])
}
