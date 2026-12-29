

# HTTPGetAction

HTTPGetAction describes an action based on HTTP Get requests.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**host** | **String** | host is the host name to connect to, defaults to the pod IP. You probably want to set \&quot;Host\&quot; in httpHeaders instead. |  [optional]
**httpHeaders** | [**List&lt;HTTPHeader&gt;**](HTTPHeader.md) | httpHeaders are the custom headers to set in the request. HTTP allows repeated headers. |  [optional]
**path** | **String** | path is the path to access on the HTTP server. |  [optional]
**port** | **String** |  | 
**protocol** | **String** | protocol selects the wire protocol for the probe connection. Nil defaults to HTTP/1.1. |  [optional]
**scheme** | **String** | scheme is the scheme to use for connecting to the host. Defaults to HTTP. |  [optional]



