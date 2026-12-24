

# IoArgoprojWorkflowV1alpha1ResumeWorkflowBody

A resume names what it resumes: the workflow's own suspension (workflow), suspend nodes (nodeFieldSelector or allNodes), or both. With none of them set, it lifts the workflow's suspension if no suspend node is waiting, and fails otherwise.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**allNodes** | **String** |  |  [optional]
**nodeFieldSelector** | **String** |  |  [optional]
**outputParameters** | **Map&lt;String, String&gt;** |  |  [optional]
**workflow** | **Boolean** |  |  [optional]



