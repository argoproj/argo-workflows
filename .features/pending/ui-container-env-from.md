Description: Show ConfigMap and Secret references from `envFrom` in the Containers tab.
Authors: [Vidhi Shah](https://github.com/vidhi-5794)
Component: UI
Issues: 13901

Select a node in the workflow graph and open the Containers tab to see which sources supply its environment variables.
The ENV FROM row shows each source's name, prefix and optional status without reading its contents.
