

# PodVolumeHealth

PodVolumeHealth contains health information for a volume used by a pod, reported by the CSI node plugin via the kubelet.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**healthConditions** | [**List&lt;VolumeHealthCondition&gt;**](VolumeHealthCondition.md) | conditions is the set of adverse conditions reported by the CSI node plugin for this volume on this node. At most 16 conditions may be reported. |  [optional]
**lastTransitionTime** | **java.time.Instant** |  |  [optional]
**name** | **String** | name matches an entry in pod.spec.volumes. | 



