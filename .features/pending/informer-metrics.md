Description: Informer queue depth and processing latency metrics for the workflow controller
Authors: [Alan Clucas](https://github.com/Joibel)
Component: Telemetry
Issues: 18154

The workflow controller publishes client-go's informer metrics: `informer_queued_items`, the number of changes waiting in each informer's queue, and `informer_processing_latency`, how long each informer takes to process a batch of changes.
Each series has an `informer_name` attribute, such as `workflows` or `pods`, naming one of the controller's informers.
Use them when the controller is slow to notice changes in the cluster, to see whether its informers are falling behind.
