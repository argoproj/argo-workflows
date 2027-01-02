

# SecurityProfileOCI

SecurityProfileOCI references a security profile stored as an artifact in an OCI registry, with an optional base profile.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**baseProfile** | [**SecurityProfileOCIBase**](SecurityProfileOCIBase.md) |  |  [optional]
**ref** | **String** | ref is the OCI reference of the profile. It must be a digest-pinned reference in canonical form, registry/repository@&lt;algorithm&gt;:&lt;digest&gt;, with the registry spelled out (for example docker.io/library/profile, not profile or docker.io/profile). Tags are rejected. The digest algorithm must be sha256, sha384, or sha512. The maximum length is 1024 characters. Pull secrets are assembled in the same way as for the container image by looking up node credentials, service account image pull secrets, and pod spec image pull secrets. | 



