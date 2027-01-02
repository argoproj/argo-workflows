

# VolumeHealthStatus

VolumeHealthStatus contains health information for a volume reported by a CSI controller or node plugin.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**healthConditions** | [**List&lt;VolumeHealthCondition&gt;**](VolumeHealthCondition.md) | healthConditions is the set of health conditions reported by a CSI plugin. At most 16 conditions may be reported. An empty list means the CSI driver either does not support volume health or has not reported it yet. If the driver supports volume health and the volume is healthy, a Healthy condition is reported. |  [optional]
**lastTransitionTime** | **java.time.Instant** |  |  [optional]



