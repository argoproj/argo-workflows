

# CgroupOptions

CgroupOptions defines options for cgroup filesystem access.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**mountMode** | **String** | mountMode controls how the cgroup filesystem is mounted in the container. Valid values are \&quot;ReadOnly\&quot; and \&quot;ReadWrite\&quot;. If not specified, the container runtime&#39;s default mount mode is used. The kubelet refuses to create a container with an unrecognized value. \&quot;ReadOnly\&quot; cannot be set when the container&#39;s privileged field is true. \&quot;ReadWrite\&quot; cannot be set when spec.hostNetwork is true and spec.hostUsers is false. |  [optional]



