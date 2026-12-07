Description: Start dependants of HTTP and plugin nodes in the reconcile that merges their result
Authors: [ricCap](https://github.com/ricCap)
Component: General
Issues: 17244

The controller merges HTTP and executor-plugin results before it starts ready nodes, as it does for pod nodes.
The reconcile that completes such a node also starts any nodes that the result makes ready to run, rather than leaving them to the next reconcile.
A result the agent has already reported is merged even when the workflow is being stopped or terminated or has passed its deadline, as a pod node's result is, rather than the node being failed.
