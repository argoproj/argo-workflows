package controller

import (
	"context"
	"errors"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func (woc *wfOperationCtx) executeResourceAgent(ctx context.Context, nodeName string, templateScope string, tmpl *wfv1.Template, orgTmpl wfv1.TemplateReferenceHolder, opts *executeTemplateOpts) (*wfv1.NodeStatus, error) {
	node, err := woc.wf.GetNodeByName(nodeName)
	if err != nil {
		_, node = woc.initializeExecutableNode(ctx, nodeName, wfv1.NodeTypeResourceAgent, templateScope, tmpl, orgTmpl, opts.boundaryID, wfv1.NodePending, opts.nodeFlag, true)
	}
	if node.Fulfilled() {
		return node, nil
	}
	if tmpl.Resource.ManifestFrom != nil {
		return node, errors.New("resource.mode agent does not support manifestFrom")
	}
	tmpl, err = woc.withOwnerReference(tmpl)
	if err != nil {
		return node, err
	}
	woc.taskSet[node.ID] = *tmpl
	return node, nil
}
