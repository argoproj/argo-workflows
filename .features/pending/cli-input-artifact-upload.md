Description: Upload input artifacts when submitting workflows from a WorkflowTemplate with the CLI
Authors: [panicboat](https://github.com/panicboat)
Component: CLI
Issues: 17291

Use `argo submit --from wftmpl/NAME --input-artifact NAME=PATH` to pass a local file as one of the WorkflowTemplate's `spec.arguments.artifacts`.
The CLI uploads the file through the Argo Server and submits the workflow with that artifact's key set to the uploaded object, so you no longer copy the file to the bucket and look up its key yourself.
Repeat the flag to upload several artifacts, for example `argo submit --from wftmpl/my-wftmpl --input-artifact data=./data.csv --input-artifact config=./config.json`.
The flag needs the Argo Server, works only with `--from` and a WorkflowTemplate, and can't be combined with `--dry-run` or `--server-dry-run`.
The Argo Server stores each file under `uploads/{namespace}/` as it does for uploads from the UI, so the `ARGO_SERVER_MAX_ARTIFACT_UPLOAD_BYTES` limit and the [abandoned upload cleanup](configure-artifact-repository.md#abandoned-upload-cleanup) apply.
