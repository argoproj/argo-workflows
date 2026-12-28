

# SecurityProfileOCIBase

SecurityProfileOCIBase specifies the base profile of an OCI security profile.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**localhostProfile** | **String** | localhostProfile indicates a base profile defined in a file on the node should be used. The profile must be preconfigured on the node to work. Must be a non-empty descending path, relative to the kubelet&#39;s configured seccomp profile location, of at most 4096 characters. Must be set if type is \&quot;Localhost\&quot;. Must NOT be set for any other type. |  [optional]
**type** | **String** | type indicates which kind of base profile will be applied. Valid options are:  Localhost - a profile defined in a file on the node should be used. RuntimeDefault - the container runtime default profile should be used. | 



