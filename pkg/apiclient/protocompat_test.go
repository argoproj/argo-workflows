package apiclient

import (
	eventsv1alpha1 "github.com/argoproj/argo-events/pkg/apis/events/v1alpha1"
	"google.golang.org/protobuf/protoadapt"
)

// The Argo Server API returns these Argo Events types directly, so they must
// keep their ProtoMessage() markers. argo-events generated with go-to-protobuf
// v0.36 or later drops them: such a bump then needs k8sproto-style wrappers.
var (
	_ protoadapt.MessageV1 = &eventsv1alpha1.EventSource{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.EventSourceList{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.Sensor{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.SensorList{}
)
