# Workflow Controller ConfigMap

## Introduction

The Workflow Controller ConfigMap is used to set controller-wide settings.

For a detailed example, please see [`workflow-controller-configmap.yaml`](./workflow-controller-configmap.yaml).

## Alternate Structure

In all versions, the configuration may be under a `config: |` key:

```yaml
# This file describes the config settings available in the workflow controller configmap
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:
  config: |
    instanceID: my-ci-controller
    artifactRepository:
      archiveLogs: true
      s3:
        endpoint: s3.amazonaws.com
        bucket: my-bucket
        region: us-west-2
        insecure: false
        accessKeySecret:
          name: my-s3-credentials
          key: accessKey
        secretKeySecret:
          name: my-s3-credentials
          key: secretKey

```

The `config: |` key is optional.
However, if the `config: |` key is not used, all nested maps under top level keys should be strings.
This makes it easier to generate the map with some configuration management tools like Kustomize.

```yaml
# This file describes the config settings available in the workflow controller configmap
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:                      # "config: |" key is optional!
  instanceID: my-ci-controller
  artifactRepository: |    # However, all nested maps must be strings
   archiveLogs: true
   s3:
     endpoint: s3.amazonaws.com
     bucket: my-bucket
     region: us-west-2
     insecure: false
     accessKeySecret:
       name: my-s3-credentials
       key: accessKey
     secretKeySecret:
       name: my-s3-credentials
       key: secretKey
```

## Config

Config contains the root of the configuration settings for the workflow controller as read from the ConfigMap called workflow-controller-configmap

### Fields

|         Field Name         |                                                 Field Type                                                  |                                                                                                                                                                                                                                                                                                                                                                         Description                                                                                                                                                                                                                                                                                                                                                                         |
|----------------------------|-------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `NodeEvents`               | [`NodeEvents`](#nodeevents)                                                                                 | NodeEvents configures how node events are emitted                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `WorkflowEvents`           | [`WorkflowEvents`](#workflowevents)                                                                         | WorkflowEvents configures how workflow events are emitted                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `Executor`                 | [`apiv1.Container`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#container-v1-core) | Executor holds container customizations for the executor to use when running pods                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `MainContainer`            | [`apiv1.Container`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#container-v1-core) | MainContainer holds container customization for the main container                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `KubeConfig`               | [`KubeConfig`](#kubeconfig)                                                                                 | KubeConfig specifies a kube config file for the wait & init containers                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `ArtifactRepository`       | [`wfv1.ArtifactRepository`](fields.md#artifactrepository)                                                   | ArtifactRepository contains the default location of an artifact repository for container artifacts                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `Namespace`                | `string`                                                                                                    | Namespace is a label selector filter to limit the controller's watch to a specific namespace                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `InstanceID`               | `string`                                                                                                    | InstanceID is a label selector to limit the controller's watch to a specific instance. It contains an arbitrary value that is carried forward into its pod labels, under the key workflows.argoproj.io/controller-instanceid, for the purposes of workflow segregation. This enables a controller to only receive workflow and pod events that it is interested about, in order to support multiple controllers in a single cluster, and ultimately allows the controller itself to be bundled as part of a higher level application. If omitted, the controller watches workflows and pods that *are not* labeled with an instance id. See [Scaling - Instance ID](https://argo-workflows.readthedocs.io/en/latest/scaling/#instance-id) for more details. |
| `MetricsConfig`            | [`MetricsConfig`](#metricsconfig)                                                                           | MetricsConfig specifies configuration for metrics emission. Metrics are enabled and emitted on localhost:9090/metrics by default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `TelemetryConfig`          | [`MetricsConfig`](#metricsconfig)                                                                           | TelemetryConfig specifies configuration for telemetry emission. Telemetry is enabled and emitted in the same endpoint as metrics by default, but can be overridden using this config.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `Parallelism`              | `int`                                                                                                       | Parallelism limits the max total parallel workflows that can execute at the same time                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `NamespaceParallelism`     | `int`                                                                                                       | NamespaceParallelism limits the max workflows that can execute at the same time in a namespace                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `ResourceRateLimit`        | [`ResourceRateLimit`](#resourceratelimit)                                                                   | ResourceRateLimit limits the rate at which pods are created                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `Persistence`              | [`PersistConfig`](#persistconfig)                                                                           | Persistence contains the workflow persistence DB configuration                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `Links`                    | `Array<`[`Link`](fields.md#link)`>`                                                                         | Links to related apps.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `Columns`                  | `Array<`[`Column`](fields.md#column)`>`                                                                     | Columns are custom columns that will be exposed in the Workflow List View.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `WorkflowDefaults`         | [`wfv1.Workflow`](fields.md#workflow)                                                                       | WorkflowDefaults are values that will apply to all Workflows from this controller, unless overridden on the Workflow-level                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `PodSpecLogStrategy`       | [`PodSpecLogStrategy`](#podspeclogstrategy)                                                                 | PodSpecLogStrategy enables the logging of podspec on controller log.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `PodGCGracePeriodSeconds`  | `int64`                                                                                                     | PodGCGracePeriodSeconds specifies the duration in seconds before a terminating pod is forcefully killed. Value must be non-negative integer. A zero value indicates that the pod will be forcefully terminated immediately. Defaults to the Kubernetes default of 30 seconds.                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `PodGCDeleteDelayDuration` | [`metav1.Duration`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#duration-v1-meta)  | PodGCDeleteDelayDuration specifies the duration before pods in the GC queue get deleted. Value must be non-negative. A zero value indicates that the pods will be deleted immediately. Defaults to 5 seconds.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `WorkflowRestrictions`     | [`WorkflowRestrictions`](#workflowrestrictions)                                                             | WorkflowRestrictions restricts the controller to executing Workflows that meet certain restrictions                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `InitialDelay`             | [`metav1.Duration`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#duration-v1-meta)  | Adds configurable initial delay (for K8S clusters with mutating webhooks) to prevent workflow getting modified by MWC.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `Images`                   | `Map<string,`[`Image`](#image)`>`                                                                           | The command/args for each image, needed when the command is not specified and the emissary executor is used. https://argo-workflows.readthedocs.io/en/latest/workflow-executors/#emissary-emissary                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `RetentionPolicy`          | [`RetentionPolicy`](#retentionpolicy)                                                                       | Workflow retention by number of workflows                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `WorkflowActionTTLSeconds` | `int64`                                                                                                     | WorkflowActionTTLSeconds is how long, in seconds, a WorkflowAction is retained after it reaches a terminal phase before the controller deletes it. Defaults to 86400 (24 hours). 0 deletes immediately.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `NavColor`                 | `string`                                                                                                    | NavColor is an ui navigation bar background color                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `SSO`                      | [`SSOConfig`](#ssoconfig)                                                                                   | SSO in settings for single-sign on                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `Header`                   | [`HeaderConfig`](#headerconfig)                                                                             | Header in settings for trusted header authentication                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `Synchronization`          | [`SyncConfig`](#syncconfig)                                                                                 | Synchronization via databases config                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `Memoization`              | [`MemoizationConfig`](#memoizationconfig)                                                                   | Memoization configures memoization cache storage. When set, cache entries are stored in a database instead of ConfigMaps. ConfigMap-based caching remains the default when omitted.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `ArtifactDrivers`          | `Array<`[`ArtifactDriver`](#artifactdriver)`>`                                                              | ArtifactDrivers lists artifact driver plugins we can use                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `FailedPodRestart`         | [`FailedPodRestartConfig`](#failedpodrestartconfig)                                                         | FailedPodRestart configures automatic restart of pods that fail before entering Running state (e.g., due to Eviction, DiskPressure, Preemption). This allows recovery from transient infrastructure issues without requiring a retryStrategy on templates.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `DisableAgentPodCreation`  | `bool`                                                                                                      | DisableAgentPodCreation disables the creation of agent pods for HTTP, Plugin and Actor templates. This is useful when external agents are responsible for executing these templates and the controller should not create agent pods. Note: when this is set to true, HTTP templates will not be reconciled and the controller will not attempt to create agent pods for them. Actor templates need the agent pod the controller creates, so their steps fail while this is true.                                                                                                                                                                                                                                                                            |
| `InitlessPod`              | [`InitlessPodConfig`](#initlesspodconfig)                                                                   | InitlessPod configures an opt-in pod layout that omits the argoexec init container. The argoexec binary is delivered to the main container via a Kubernetes image volume (KEP-4639 — Beta in K8s 1.33 behind a feature gate, GA in 1.36), and a new `supervisor` container replaces `wait`, taking on pre-main responsibilities (template write, script staging, input artifact download, readiness signaling) in addition to its existing post-main work.                                                                                                                                                                                                                                                                                                  |
| `HotWorkers`               | [`HotWorkersConfig`](#hotworkersconfig)                                                                     | HotWorkers runs container and script templates that set `pool` on pools of long-lived worker pods instead of a pod for each run. Off by default. EXPERIMENTAL: may change in incompatible ways. See [Hot Workers](https://argo-workflows.readthedocs.io/en/latest/hot-workers/) for more details.                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `Actors`                   | [`ActorsConfig`](#actorsconfig)                                                                             | Actors runs the steps of actor templates in long-lived Agent Substrate actors, which keep their memory, processes and files between steps, instead of in pods. Off by default: actor templates are available only while `actors.substrate` is set. BETA: may change in incompatible ways in future minor releases. See [Actor Templates](https://argo-workflows.readthedocs.io/en/latest/actor-template/) for more details.                                                                                                                                                                                                                                                                                                                                 |

## NodeEvents

NodeEvents configures how node events are emitted

### Fields

| Field Name  | Field Type |                                                     Description                                                      |
|-------------|------------|----------------------------------------------------------------------------------------------------------------------|
| `Enabled`   | `bool`     | Enabled controls whether node events are emitted                                                                     |
| `SendAsPod` | `bool`     | SendAsPod emits events as if from the Pod instead of the Workflow with annotations linking the event to the Workflow |

## WorkflowEvents

WorkflowEvents configures how workflow events are emitted

### Fields

| Field Name | Field Type |                     Description                      |
|------------|------------|------------------------------------------------------|
| `Enabled`  | `bool`     | Enabled controls whether workflow events are emitted |

## KubeConfig

KubeConfig is used for wait & init sidecar containers to communicate with a k8s apiserver by an out-of-cluster method; it is used when the workflow controller is in a different cluster from the workflow workloads

### Fields

|  Field Name  | Field Type |                                    Description                                     |
|--------------|------------|------------------------------------------------------------------------------------|
| `SecretName` | `string`   | SecretName of the kubeconfig secret may not be empty if kuebConfig specified       |
| `SecretKey`  | `string`   | SecretKey of the kubeconfig in the secret may not be empty if kubeConfig specified |
| `VolumeName` | `string`   | VolumeName of kubeconfig, default to 'kubeconfig'                                  |
| `MountPath`  | `string`   | MountPath of the kubeconfig secret, default to '/kube/config'                      |

## MetricsConfig

MetricsConfig defines a config for a metrics server

### Fields

|   Field Name    |                                                                                                                                        Field Type                                                                                                                                        |                                                                          Description                                                                           |
|-----------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Enabled`       | `bool`                                                                                                                                                                                                                                                                                   | Enabled controls metric emission. Default is true, set "enabled: false" to turn off                                                                            |
| `DisableLegacy` | `bool`                                                                                                                                                                                                                                                                                   | DisableLegacy turns off legacy metrics. Deprecated: Legacy metrics are now removed, this field is ignored.                                                     |
| `MetricsTTL`    | `TTL` (TTL is a time.Duration wrapper that supports human-readable unmarshalling, since time.Duration forces you to specify in millis and does not support days. See https://stackoverflow.com/questions/48050945/how-to-unmarshal-json-into-durations (underlying type: time.Duration)) | MetricsTTL sets how often custom metrics are cleared from memory                                                                                               |
| `Path`          | `string`                                                                                                                                                                                                                                                                                 | Path is the path where metrics are emitted. Must start with a "/". Default is "/metrics"                                                                       |
| `Port`          | `int`                                                                                                                                                                                                                                                                                    | Port is the port where metrics are emitted. Default is "9090"                                                                                                  |
| `IgnoreErrors`  | `bool`                                                                                                                                                                                                                                                                                   | IgnoreErrors is a flag that instructs prometheus to ignore metric emission errors                                                                              |
| `Secure`        | `bool`                                                                                                                                                                                                                                                                                   | Secure is a flag that starts the metrics servers using TLS, defaults to true                                                                                   |
| `Modifiers`     | `Map<string,`[`MetricModifier`](#metricmodifier)`>`                                                                                                                                                                                                                                      | Modifiers configure metrics by name                                                                                                                            |
| `Temporality`   | `MetricsTemporality` (MetricsTemporality defines the temporality of OpenTelemetry metrics (underlying type: string))                                                                                                                                                                     | Temporality of the OpenTelemetry metrics. Enum of Cumulative or Delta, defaulting to Cumulative. No effect on Prometheus metrics, which are always Cumulative. |

## MetricModifier

MetricModifier are modifiers for an individual named metric to change their behaviour

### Fields

|      Field Name      |    Field Type    |                                                 Description                                                  |
|----------------------|------------------|--------------------------------------------------------------------------------------------------------------|
| `Disabled`           | `bool`           | Disabled disables the emission of this metric completely                                                     |
| `DisabledAttributes` | `Array<string>`  | DisabledAttributes lists labels for this metric to remove those attributes to save on cardinality            |
| `HistogramBuckets`   | `Array<float64>` | HistogramBuckets allow configuring of the buckets used in a histogram Has no effect on non-histogram buckets |

## ResourceRateLimit

### Fields

| Field Name | Field Type |                      Description                       |
|------------|------------|--------------------------------------------------------|
| `Limit`    | `float64`  | Limit is the maximum rate at which pods can be created |
| `Burst`    | `int`      | Burst allows temporary spikes above the limit          |

## PersistConfig

PersistConfig contains workflow persistence configuration

### Fields

|         Field Name         |                                                                                                                                        Field Type                                                                                                                                        |                                                   Description                                                    |
|----------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------|
| `PostgreSQL`               | [`PostgreSQLConfig`](#postgresqlconfig)                                                                                                                                                                                                                                                  | PostgreSQL configuration for PostgreSQL database, don't use MySQL at the same time                               |
| `MySQL`                    | [`MySQLConfig`](#mysqlconfig)                                                                                                                                                                                                                                                            | MySQL configuration for MySQL database, don't use PostgreSQL at the same time                                    |
| `ConnectionPool`           | [`ConnectionPool`](#connectionpool)                                                                                                                                                                                                                                                      | Pooled connection settings for all types of database connections                                                 |
| `DBReconnectConfig`        | [`DBReconnectConfig`](#dbreconnectconfig)                                                                                                                                                                                                                                                | DBReconnectConfig are configuration options for database retries and reconnections                               |
| `ConnectionTimeoutSeconds` | `int32`                                                                                                                                                                                                                                                                                  | ConnectionTimeoutSeconds is the timeout in seconds for establishing a database connection, 5 seconds if not set. |
| `NodeStatusOffload`        | `bool`                                                                                                                                                                                                                                                                                   | NodeStatusOffload saves node status only to the persistence DB to avoid the 1MB limit in etcd                    |
| `Archive`                  | `bool`                                                                                                                                                                                                                                                                                   | Archive completed and Workflows to persistence so you can access them after they're removed from kubernetes      |
| `ArchiveLabelSelector`     | [`metav1.LabelSelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#labelselector-v1-meta)                                                                                                                                                                     | ArchiveLabelSelector holds LabelSelector to determine which Workflows to archive                                 |
| `ArchiveTTL`               | `TTL` (TTL is a time.Duration wrapper that supports human-readable unmarshalling, since time.Duration forces you to specify in millis and does not support days. See https://stackoverflow.com/questions/48050945/how-to-unmarshal-json-into-durations (underlying type: time.Duration)) | ArchiveTTL is the time to live for archived Workflows                                                            |
| `ClusterName`              | `string`                                                                                                                                                                                                                                                                                 | ClusterName is the name of the cluster (or technically controller) for the persistence database                  |
| `SkipMigration`            | `bool`                                                                                                                                                                                                                                                                                   | SkipMigration skips database migration even if needed                                                            |

## PostgreSQLConfig

PostgreSQLConfig contains PostgreSQL-specific database configuration

### Fields

|    Field Name    |                                                         Field Type                                                          |                                     Description                                      |
|------------------|-----------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------|
| `Host`           | `string`                                                                                                                    | Host is the database server hostname                                                 |
| `Port`           | `int`                                                                                                                       | Port is the database server port                                                     |
| `Database`       | `string`                                                                                                                    | Database is the name of the database to connect to                                   |
| `TableName`      | `string`                                                                                                                    | TableName is the name of the table to use, must be set                               |
| `UsernameSecret` | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | UsernameSecret references a secret containing the database username                  |
| `PasswordSecret` | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | PasswordSecret references a secret containing the database password                  |
| `SSL`            | `bool`                                                                                                                      | SSL enables SSL connection to the database                                           |
| `SSLMode`        | `string`                                                                                                                    | SSLMode specifies the SSL mode (disable, require, verify-ca, verify-full)            |
| `AzureToken`     | [`AzureTokenConfig`](#azuretokenconfig)                                                                                     | AzureToken specifies if the password should be fetched as an Azure token             |
| `AWSRDSToken`    | [`AWSRDSTokenConfig`](#awsrdstokenconfig)                                                                                   | AWSRDSToken specifies if the password should be fetched as an AWS RDS IAM auth token |

## AzureTokenConfig

### Fields

| Field Name | Field Type |                                                       Description                                                       |
|------------|------------|-------------------------------------------------------------------------------------------------------------------------|
| `Enabled`  | `bool`     | Enabled enables Azure token fetching                                                                                    |
| `Scope`    | `string`   | Scope is the scope to request the token for. Defaults to "https://ossrdbms-aad.database.windows.net/.default" if empty. |

## AWSRDSTokenConfig

### Fields

| Field Name | Field Type |                              Description                              |
|------------|------------|-----------------------------------------------------------------------|
| `Enabled`  | `bool`     | Enabled enables AWS RDS IAM auth token fetching                       |
| `Region`   | `string`   | Region is the AWS region of the RDS instance. Auto-detected if empty. |

## MySQLConfig

MySQLConfig contains MySQL-specific database configuration

### Fields

|    Field Name    |                                                         Field Type                                                          |                             Description                             |
|------------------|-----------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------|
| `Host`           | `string`                                                                                                                    | Host is the database server hostname                                |
| `Port`           | `int`                                                                                                                       | Port is the database server port                                    |
| `Database`       | `string`                                                                                                                    | Database is the name of the database to connect to                  |
| `TableName`      | `string`                                                                                                                    | TableName is the name of the table to use, must be set              |
| `UsernameSecret` | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | UsernameSecret references a secret containing the database username |
| `PasswordSecret` | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | PasswordSecret references a secret containing the database password |
| `Options`        | `Map<string,string>`                                                                                                        | Options contains additional MySQL connection options                |

## ConnectionPool

ConnectionPool contains database connection pool settings

### Fields

|    Field Name     |                                                                                                                                        Field Type                                                                                                                                        |                                Description                                 |
|-------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------|
| `MaxIdleConns`    | `int`                                                                                                                                                                                                                                                                                    | MaxIdleConns sets the maximum number of idle connections in the pool       |
| `MaxOpenConns`    | `int`                                                                                                                                                                                                                                                                                    | MaxOpenConns sets the maximum number of open connections to the database   |
| `ConnMaxLifetime` | `TTL` (TTL is a time.Duration wrapper that supports human-readable unmarshalling, since time.Duration forces you to specify in millis and does not support days. See https://stackoverflow.com/questions/48050945/how-to-unmarshal-json-into-durations (underlying type: time.Duration)) | ConnMaxLifetime sets the maximum amount of time a connection may be reused |

## DBReconnectConfig

DBReconnectConfig contains database reconnect settings

### Fields

|     Field Name     | Field Type |                                                           Description                                                           |
|--------------------|------------|---------------------------------------------------------------------------------------------------------------------------------|
| `MaxRetries`       | `int`      | MaxRetries defines how many connection attempts should be made before we give up. Default: 5                                    |
| `BaseDelaySeconds` | `int`      | BaseDelaySeconds delays retries by this amount multiplied by the retryMultiple, capped to `maxDelaySeconds`. Default: 0 (100ms) |
| `MaxDelaySeconds`  | `int`      | MaxDelaySeconds the absolute upper limit to wait before retrying. Default: 30                                                   |
| `RetryMultiple`    | `float64`  | RetryMultiple is the growth factor for `baseDelaySeconds`. Default: 2.0                                                         |

## PodSpecLogStrategy

PodSpecLogStrategy contains the configuration for logging the pod spec in controller log for debugging purpose

### Fields

| Field Name  | Field Type | Description |
|-------------|------------|-------------|
| `FailedPod` | `bool`     | -           |
| `AllPods`   | `bool`     | -           |

## WorkflowRestrictions

WorkflowRestrictions contains restrictions for workflow execution

### Fields

|      Field Name       |                                                         Field Type                                                         |                         Description                          |
|-----------------------|----------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------|
| `TemplateReferencing` | `TemplateReferencing` (TemplateReferencing defines how templates can be referenced in workflows (underlying type: string)) | TemplateReferencing controls how templates can be referenced |

## Image

Image contains command and entrypoint configuration for container images

### Fields

|  Field Name  |   Field Type    |                  Description                  |
|--------------|-----------------|-----------------------------------------------|
| `Entrypoint` | `Array<string>` | Entrypoint overrides the container entrypoint |
| `Cmd`        | `Array<string>` | Cmd overrides the container command           |

## RetentionPolicy

RetentionPolicy configures workflow retention by number of workflows.

### Fields

| Field Name  | Field Type |                       Description                        |
|-------------|------------|----------------------------------------------------------|
| `Completed` | `int`      | Completed is the number of completed Workflows to retain |
| `Failed`    | `int`      | Failed is the number of failed Workflows to retain       |
| `Errored`   | `int`      | Errored is the number of errored Workflows to retain     |

## SSOConfig

SSOConfig contains single sign-on configuration settings

### Fields

|       Field Name       |                                                         Field Type                                                          |                                                                 Description                                                                 |
|------------------------|-----------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------|
| `Issuer`               | `string`                                                                                                                    | Issuer is the OIDC issuer URL                                                                                                               |
| `IssuerAlias`          | `string`                                                                                                                    | IssuerAlias is an optional alias for the issuer                                                                                             |
| `ClientID`             | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | ClientID references a secret containing the OIDC client ID                                                                                  |
| `ClientSecret`         | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | ClientSecret references a secret containing the OIDC client secret                                                                          |
| `RedirectURL`          | `string`                                                                                                                    | RedirectURL is the OIDC redirect URL                                                                                                        |
| `LogoutRedirectURL`    | `string`                                                                                                                    | LogoutRedirectURL is the absolute URL to redirect to after logout; it is also used as the post-logout redirect URI for OIDC provider logout |
| `RBAC`                 | [`RBACConfig`](#rbacconfig)                                                                                                 | RBAC contains role-based access control settings                                                                                            |
| `Scopes`               | `Array<string>`                                                                                                             | additional scopes (on top of "openid")                                                                                                      |
| `SessionExpiry`        | [`metav1.Duration`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#duration-v1-meta)                  | SessionExpiry specifies how long user sessions last                                                                                         |
| `CustomGroupClaimName` | `string`                                                                                                                    | CustomGroupClaimName will override the groups claim name                                                                                    |
| `UserInfoPath`         | `string`                                                                                                                    | UserInfoPath specifies the path to user info endpoint                                                                                       |
| `InsecureSkipVerify`   | `bool`                                                                                                                      | InsecureSkipVerify skips TLS certificate verification                                                                                       |
| `FilterGroupsRegex`    | `Array<string>`                                                                                                             | FilterGroupsRegex filters groups using regular expressions                                                                                  |
| `RootCA`               | `string`                                                                                                                    | custom PEM encoded CA certificate file contents                                                                                             |

## RBACConfig

RBACConfig contains role-based access control configuration

### Fields

| Field Name | Field Type |               Description                |
|------------|------------|------------------------------------------|
| `Enabled`  | `bool`     | Enabled controls whether RBAC is enabled |

## HeaderConfig

HeaderConfig contains trusted header authentication configuration settings.

### Fields

|     Field Name      |                 Field Type                  |                         Description                          |
|---------------------|---------------------------------------------|--------------------------------------------------------------|
| `Issuer`            | [`ClaimSource`](#claimsource)               | Issuer configures the issuer claim.                          |
| `Subject`           | [`ClaimSource`](#claimsource)               | Subject configures the subject claim.                        |
| `Email`             | [`ClaimSource`](#claimsource)               | Email configures the email claim.                            |
| `PreferredUsername` | [`ClaimSource`](#claimsource)               | PreferredUsername configures the preferred_username claim.   |
| `Groups`            | [`GroupClaimSource`](#groupclaimsource)     | Groups configures the groups claim.                          |
| `SharedSecret`      | [`SharedSecretHeader`](#sharedsecretheader) | SharedSecret configures authentication of the trusted proxy. |
| `RBAC`              | [`RBACConfig`](#rbacconfig)                 | RBAC configures role-based access controls                   |

## ClaimSource

ClaimSource specifies how to populate a claim.

### Fields

| Field Name | Field Type |                         Description                          |
|------------|------------|--------------------------------------------------------------|
| `Header`   | `string`   | Header specifies the HTTP header containing the claim value. |
| `Value`    | `string`   | Value specifies a static value for the claim.                |

## GroupClaimSource

GroupClaimSource specifies how to populate the groups claim.

### Fields

| Field Name | Field Type |                         Description                          |
|------------|------------|--------------------------------------------------------------|
| `Header`   | `string`   | Header specifies the HTTP header containing the claim value. |
| `Value`    | `string`   | Value specifies a static value for the claim.                |

## SharedSecretHeader

SharedSecretHeader configures a shared secret used to authenticate the trusted authentication proxy.

### Fields

|   Field Name    |                                                         Field Type                                                          |                                         Description                                         |
|-----------------|-----------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------|
| `Header`        | `string`                                                                                                                    | Header specifies the HTTP header containing the shared secret.                              |
| `RequiredValue` | [`apiv1.SecretKeySelector`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#secretkeyselector-v1-core) | RequiredValue references the Kubernetes Secret containing the expected shared secret value. |

## SyncConfig

SyncConfig contains synchronization configuration for database locks (semaphores and mutexes)

### Fields

|          Field Name          |                Field Type                 |                                                                                                                Description                                                                                                                 |
|------------------------------|-------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `PostgreSQL`                 | [`PostgreSQLConfig`](#postgresqlconfig)   | PostgreSQL configuration for PostgreSQL database, don't use MySQL at the same time                                                                                                                                                         |
| `MySQL`                      | [`MySQLConfig`](#mysqlconfig)             | MySQL configuration for MySQL database, don't use PostgreSQL at the same time                                                                                                                                                              |
| `ConnectionPool`             | [`ConnectionPool`](#connectionpool)       | Pooled connection settings for all types of database connections                                                                                                                                                                           |
| `DBReconnectConfig`          | [`DBReconnectConfig`](#dbreconnectconfig) | DBReconnectConfig are configuration options for database retries and reconnections                                                                                                                                                         |
| `ConnectionTimeoutSeconds`   | `int32`                                   | ConnectionTimeoutSeconds is the timeout in seconds for establishing a database connection, 5 seconds if not set.                                                                                                                           |
| `EnableAPI`                  | `bool`                                    | EnableAPI enables the database synchronization API                                                                                                                                                                                         |
| `ControllerName`             | `string`                                  | ControllerName sets a unique name for this controller instance                                                                                                                                                                             |
| `SkipMigration`              | `bool`                                    | SkipMigration skips database migration if needed                                                                                                                                                                                           |
| `LimitTableName`             | `string`                                  | LimitTableName customizes the table name for semaphore limits, if not set, the default value is "sync_limit"                                                                                                                               |
| `StateTableName`             | `string`                                  | StateTableName customizes the table name for current lock state, if not set, the default value is "sync_state"                                                                                                                             |
| `ControllerTableName`        | `string`                                  | ControllerTableName customizes the table name for controller heartbeats, if not set, the default value is "sync_controller"                                                                                                                |
| `LockTableName`              | `string`                                  | LockTableName customizes the table name for lock coordination data, if not set, the default value is "sync_lock"                                                                                                                           |
| `PollSeconds`                | `int`                                     | PollSeconds specifies how often to check for lock changes, if not set, the default value is 5 seconds                                                                                                                                      |
| `HeartbeatSeconds`           | `int`                                     | HeartbeatSeconds specifies how often to update controller heartbeat, if not set, the default value is 60 seconds                                                                                                                           |
| `InactiveControllerSeconds`  | `int`                                     | InactiveControllerSeconds specifies when to consider a controller dead, if not set, the default value is 300 seconds                                                                                                                       |
| `SemaphoreLimitCacheSeconds` | `int64`                                   | SemaphoreLimitCacheSeconds specifies the duration in seconds before the workflow controller will re-fetch the limit for a semaphore from its associated data source. Defaults to 0 seconds (re-fetch every time the semaphore is checked). |

## MemoizationConfig

MemoizationConfig contains memoization cache configuration for database-backed storage. When configured, cache entries are stored in the specified database table instead of ConfigMaps.

### Fields

|         Field Name         |                Field Type                 |                                                                                      Description                                                                                       |
|----------------------------|-------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `PostgreSQL`               | [`PostgreSQLConfig`](#postgresqlconfig)   | PostgreSQL configuration for PostgreSQL database, don't use MySQL at the same time                                                                                                     |
| `MySQL`                    | [`MySQLConfig`](#mysqlconfig)             | MySQL configuration for MySQL database, don't use PostgreSQL at the same time                                                                                                          |
| `ConnectionPool`           | [`ConnectionPool`](#connectionpool)       | Pooled connection settings for all types of database connections                                                                                                                       |
| `DBReconnectConfig`        | [`DBReconnectConfig`](#dbreconnectconfig) | DBReconnectConfig are configuration options for database retries and reconnections                                                                                                     |
| `ConnectionTimeoutSeconds` | `int32`                                   | ConnectionTimeoutSeconds is the timeout in seconds for establishing a database connection, 5 seconds if not set.                                                                       |
| `TableName`                | `string`                                  | TableName is the name of the table to use for memoization cache entries. Defaults to "cache_entries"; use at most 48 lowercase letters, digits or underscores, starting with a letter. |
| `SkipMigration`            | `bool`                                    | SkipMigration skips schema migrations by the leader, including after memoization configuration changes.                                                                                |

## ArtifactDriver

ArtifactDriver is a plugin for an artifact driver

### Fields

|         Field Name         |                           Field Type                            |                                           Description                                            |
|----------------------------|-----------------------------------------------------------------|--------------------------------------------------------------------------------------------------|
| `Name`                     | `wfv1.ArtifactPluginName` (string (name of an artifact plugin)) | Name is the name of the artifact driver plugin                                                   |
| `Image`                    | `string`                                                        | Image is the docker image of the artifact driver                                                 |
| `ConnectionTimeoutSeconds` | `int32`                                                         | ConnectionTimeoutSeconds is the timeout for the artifact driver connection, 5 seconds if not set |

## FailedPodRestartConfig

FailedPodRestartConfig configures automatic restart of pods that fail before entering Running state. This is useful for recovering from transient infrastructure issues like node eviction due to DiskPressure or MemoryPressure without requiring a retryStrategy on every template.

### Fields

|  Field Name   | Field Type |                                                                                                                        Description                                                                                                                        |
|---------------|------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Enabled`     | `bool`     | Enabled enables automatic restart of pods that fail before entering Running state. When enabled, pods that fail due to infrastructure issues (like eviction) without ever running their main container will be automatically recreated. Default is false. |
| `MaxRestarts` | `int32`    | MaxRestarts is the maximum number of automatic restarts per node before giving up. This prevents infinite restart loops. Default is 3.                                                                                                                    |

## InitlessPodConfig

InitlessPodConfig configures the init-less pod layout. BETA — off by default and may change in incompatible ways in future minor releases before being promoted to stable. See Config.InitlessPod.

### Fields

| Field Name | Field Type |                                                                           Description                                                                           |
|------------|------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Enabled`  | `bool`     | Enabled selects the init-less pod layout for all workflow pods scheduled by this controller. Default is false (legacy pod layout with argoexec init container). |

## HotWorkersConfig

HotWorkersConfig configures pools of long-lived worker pods for templates that set `pool`. A pooled task is one attempt of a node whose template sets `pool`. All durations are whole seconds. A setting outside its limits makes the workflow controller exit with an error naming it, both when the controller starts and when it reads the changed configmap, so the controller doesn't run until you fix the setting. EXPERIMENTAL: off by default, and may change in incompatible ways. See Config.HotWorkers.

### Fields

|           Field Name            | Field Type |                                                                                                                                                                                                              Description                                                                                                                                                                                                               |
|---------------------------------|------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Enabled`                       | `bool`     | Enabled turns hot workers on. Default is false, which fails any node whose template sets `pool`. Enabling it needs the optional hot workers RBAC component (manifests/components/hot-workers), which lets the controller manage Deployments. The workflow controller reads it only when it starts, so restart the controller after changing it. Turning it off while pooled tasks are queued or running isn't supported.               |
| `LeaseSlackSeconds`             | `int64`    | LeaseSlackSeconds is how long past a claimed task's deadline the controller waits for its worker before interrupting the task, and how long after interrupting a task it waits for its worker to confirm the task stopped before treating it as stopped. It must be at least 1. Default is 300.                                                                                                                                        |
| `DefaultRetentionSeconds`       | `int64`    | DefaultRetentionSeconds is how long a pool is kept once no task uses it, for templates whose pool doesn't set retentionSeconds. It must be at least 1, although a template's retentionSeconds can be 0. Default is 600.                                                                                                                                                                                                                |
| `TerminationGracePeriodSeconds` | `int64`    | TerminationGracePeriodSeconds is the worker pods' termination grace period. It must be greater than releaseReserveSeconds. Default is 30.                                                                                                                                                                                                                                                                                              |
| `ReleaseReserveSeconds`         | `int64`    | ReleaseReserveSeconds is how long before the end of the grace period a worker that is being stopped stops its running task, so it can hand the task back for another worker. It must be at least 3, to leave time for main to kill the task's processes (SIGTERM, then SIGKILL after half the reserve), for the worker to notice main has stopped and to delete its claim, and less than terminationGracePeriodSeconds. Default is 10. |

## ActorsConfig

ActorsConfig configures actor templates: steps that run in long-lived Agent Substrate actors, which keep their memory, processes and files between steps, instead of in pods. Actor templates are available only while `actors.substrate` is set; without it, the workflow controller refuses every workflow with an actor template. The key is parsed strictly: an unknown key or a value of the wrong type stops the workflow controller, as for any other key. A setting that parses but cannot be used does not stop it: the workflow controller logs the error and keeps running, with actor templates unavailable. The workflow controller applies a changed `actors` key without a restart, but keeps the last good one if the changed one cannot be used. See [Actor Templates](https://argo-workflows.readthedocs.io/en/latest/actor-template/) for more details. BETA: off by default, and may change in incompatible ways in future minor releases.

### Fields

|     Field Name      |                                                 Field Type                                                 |                                                                                                                                                    Description                                                                                                                                                    |
|---------------------|------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Substrate`         | [`SubstrateConfig`](#substrateconfig)                                                                      | Substrate connects the workflow controller to the Agent Substrate that runs the actors. Required to use actor templates.                                                                                                                                                                                          |
| `Limits`            | [`ActorLimits`](#actorlimits)                                                                              | Limits sizes actors.                                                                                                                                                                                                                                                                                              |
| `SignedURLLifetime` | [`metav1.Duration`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#duration-v1-meta) | SignedURLLifetime is the longest an actor step's pre-signed S3 artifact URLs stay valid. A step's URLs expire sooner, shortly after its deadline plus its grace period, when that comes first. A step with artifacts must finish within it. It must be between 1m and 168h, the longest S3 allows. Default is 6h. |

## SubstrateConfig

SubstrateConfig connects the workflow controller to Agent Substrate's control API and says how actors are made. See Config.Actors.

### Fields

|    Field Name    |                                                 Field Type                                                 |                                                                                                                                                                                                                                                                                                                                                                                                                                      Description                                                                                                                                                                                                                                                                                                                                                                                                                                       |
|------------------|------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Address`        | `string`                                                                                                   | Address is the host and port of Agent Substrate's control API, for example `api.ate-system.svc:443`. Required.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `CAFile`         | `string`                                                                                                   | CAFile is the PEM file of the certificate authorities that issue the control API's TLS certificate. Required.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `TokenFile`      | `string`                                                                                                   | TokenFile holds the token the workflow controller presents to the control API: a projected ServiceAccount token with audience `api.ate-system.svc`. It is read again for every call, so a rotated token is picked up. Required.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `CallTimeout`    | [`metav1.Duration`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.32/#duration-v1-meta) | CallTimeout is the longest the workflow controller waits for an answer to a call to the control API. If Agent Substrate cannot be reached or does not answer in time, the call fails, and the actor step stays Pending and is retried with backoff. A call that resumes an actor may take up to 40s, or CallTimeout if longer. A call that waits for a snapshot to be stored, to suspend, checkpoint or fork an actor, may take up to 10m. It must be more than 0 and at most 1m. Default is 10s.                                                                                                                                                                                                                                                                                                                                                                                      |
| `Issuer`         | [`SubstrateIssuer`](#substrateissuer)                                                                      | Issuer is the issuer of the JWTs that name actors, which argo-agent verifies. Required.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `ExecutorImage`  | `string`                                                                                                   | ExecutorImage is the argoexec image mounted into every actor to run its steps. Default is the workflow controller's executor image (`--executor-image`). Either way it must be pinned by digest, for example `quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>`: Agent Substrate requires it, because changing the image invalidates snapshots. The image is used as given; tags are not resolved.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `ClusterDomain`  | `string`                                                                                                   | ClusterDomain is the cluster's DNS domain, which actors reach argo-agent under, as `<agent>.argo-agents.<namespace>.svc.<clusterDomain>`. Default is `cluster.local`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `Atespaces`      | `Map<string,string>`                                                                                       | Atespaces maps each Kubernetes namespace whose workflows may run actor steps to the Agent Substrate atespace its actors live in. The `"*"` key maps every namespace not listed, and `{{namespace}}` in an atespace is replaced by the namespace's name. Unset, it is `{"*": "{{namespace}}"}`: each namespace's actors live in the atespace of the same name. Without `"*"`, namespaces not listed cannot run actor steps. The atespace must exist, and the workflow controller must be its editor. Never reuse the name of a deleted atespace, as a re-created namespace would with `{{namespace}}`: map it to a new name. Several namespaces may share an atespace, but Agent Substrate then does not isolate them from each other, and an atespace must never be shared with another user of the same Agent Substrate, such as kagent, which also names atespaces after namespaces. |
| `WorkerSelector` | `Map<string,string>`                                                                                       | WorkerSelector selects, by label, the Agent Substrate worker pools that actors run on, in the namespaces that set no workerSelector of their own (Namespaces). Unset, any worker pool Agent Substrate offers the atespace may run them. An actor's placement is fixed when it is created.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `WorkerPools`    | `Map<string,`[`SubstrateWorkerPool`](#substrateworkerpool)`>`                                              | WorkerPools names the worker pools a workflow may pick for its actors with the `workflows.argoproj.io/actor-pool` annotation, on the workflow or on an actor template, in place of the namespace's worker selector.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `Namespaces`     | `Map<string,`[`SubstrateNamespace`](#substratenamespace)`>`                                                | Namespaces sets where the actors of the namespaces listed run.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `Egress`         | `Array<`[`SubstrateEgressRule`](#substrateegressrule)`>`                                                   | Egress lets every actor reach these hosts over HTTPS on port 443, besides argo-agent and the artifact repository's S3 store. An actor step's artifacts may be in an S3 store other than the artifact repository's only if its host is listed here. The egress gateway intercepts the TLS connection, so actors trust its certificate authority: the gateway's and the public trust bundles are mounted into every actor, and SSL_CERT_FILE points at them. A rule can put a credential from a Secret in the workflow's namespace in a request header, which Agent Substrate's credential provider reads; the credential never enters the actor. An actor's egress is fixed when it first runs.                                                                                                                                                                                         |

## SubstrateIssuer

SubstrateIssuer is the issuer of the JWTs that name actors. See Config.Actors.

### Fields

|  Field Name   |                   Field Type                    |                                  Description                                   |
|---------------|-------------------------------------------------|--------------------------------------------------------------------------------|
| `URL`         | `string`                                        | URL identifies the issuer, for example `https://idp.ate-system.svc`. Required. |
| `TrustBundle` | [`SubstrateTrustBundle`](#substratetrustbundle) | TrustBundle holds the certificate authority of the issuer.                     |

## SubstrateTrustBundle

SubstrateTrustBundle names the ClusterTrustBundle that holds the issuer's certificate authority. See Config.Actors.

### Fields

|  Field Name  | Field Type |                                                  Description                                                   |
|--------------|------------|----------------------------------------------------------------------------------------------------------------|
| `SignerName` | `string`   | SignerName is the ClusterTrustBundle signer name, for example `servicedns.podcert.ate.dev/identity`. Required. |

## SubstrateWorkerPool

SubstrateWorkerPool is a worker pool that workflows may pick by name. See Config.Actors.

### Fields

|    Field Name    |      Field Type      |                                          Description                                           |
|------------------|----------------------|------------------------------------------------------------------------------------------------|
| `WorkerSelector` | `Map<string,string>` | WorkerSelector selects the pool's Agent Substrate worker pools by label. Required.             |
| `Namespaces`     | `Array<string>`      | Namespaces lists the namespaces whose workflows may pick the pool. Unset, every namespace may. |

## SubstrateNamespace

SubstrateNamespace is where one namespace's actors run. See Config.Actors.

### Fields

|    Field Name    |      Field Type      |                                     Description                                     |
|------------------|----------------------|-------------------------------------------------------------------------------------|
| `WorkerSelector` | `Map<string,string>` | WorkerSelector replaces actors.substrate.workerSelector for the namespace's actors. |

## SubstrateEgressRule

SubstrateEgressRule lets actors reach one host over HTTPS on port 443. See Config.Actors.

### Fields

|  Field Name  |                        Field Type                         |                                                                                                      Description                                                                                                      |
|--------------|-----------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Host`       | `string`                                                  | Host is the host's DNS name, in lowercase, for example `llm-gateway.example`. Required.                                                                                                                               |
| `Credential` | [`SubstrateEgressCredential`](#substrateegresscredential) | Credential, if set, replaces the value of a header in each request to the host that carries that header. The gateway never adds the header: a request must carry it, with a placeholder value, to get the credential. |

## SubstrateEgressCredential

SubstrateEgressCredential puts a credential in a request header. See Config.Actors.

### Fields

|   Field Name   |                    Field Type                     |                                                                                           Description                                                                                           |
|----------------|---------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Header`       | `string`                                          | Header is the header's name. Default is `Authorization`.                                                                                                                                        |
| `Prefix`       | `string`                                          | Prefix goes before the credential in the header's value, for example `Bearer` followed by a space.                                                                                              |
| `SecretKeyRef` | [`SubstrateSecretKeyRef`](#substratesecretkeyref) | SecretKeyRef is the Secret key, in the workflow's namespace, that holds the credential. Agent Substrate's credential provider reads it, and needs `get` on Secrets in that namespace. Required. |

## SubstrateSecretKeyRef

SubstrateSecretKeyRef names a key of a Secret in the workflow's namespace. See Config.Actors.

### Fields

| Field Name | Field Type |                            Description                            |
|------------|------------|-------------------------------------------------------------------|
| `Name`     | `string`   | Name is the Secret's name. Required.                              |
| `Key`      | `string`   | Key is the key in the Secret. Required.                           |
| `Optional` | `bool`     | Optional must not be true: a rule's credential is never optional. |

## ActorLimits

ActorLimits sizes actors. See Config.Actors.

### Fields

|  Field Name  |                           Field Type                            |                                                                                                                  Description                                                                                                                   |
|--------------|-----------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Default`    | [`ActorSize`](#actorsize)                                       | Default is the size of an actor whose template sets none, key by key. An actor's size is reserved whole on its worker while it runs, unlike a pod's requests and limits, and a suspended actor holds none. Default is 1 CPU and 1Gi of memory. |
| `Max`        | [`ActorSize`](#actorsize)                                       | Max is the largest size an actor may ask for. Unset, there is no limit.                                                                                                                                                                        |
| `Namespaces` | `Map<string,`[`ActorNamespaceLimits`](#actornamespacelimits)`>` | Namespaces overrides Max, key by key, for the namespaces listed.                                                                                                                                                                               |

## ActorSize

ActorSize is an actor's CPU and memory. See Config.Actors.

### Fields

| Field Name |     Field Type      |          Description          |
|------------|---------------------|-------------------------------|
| `CPU`      | `resource.Quantity` | CPU is the actor's CPU.       |
| `Memory`   | `resource.Quantity` | Memory is the actor's memory. |

## ActorNamespaceLimits

ActorNamespaceLimits are a namespace's own limits. See Config.Actors.

### Fields

| Field Name |        Field Type         |                          Description                           |
|------------|---------------------------|----------------------------------------------------------------|
| `Max`      | [`ActorSize`](#actorsize) | Max overrides actors.limits.max, key by key, in the namespace. |
