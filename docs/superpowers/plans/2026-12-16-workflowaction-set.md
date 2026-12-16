# WorkflowAction `Set` Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `argo node set` / the `SetWorkflow` API, and the UI's suspend-node resume, stop writing Workflows from the server: `SetWorkflow` creates a `Set` WorkflowAction that the controller applies, and the UI resumes with output parameters in one Resume action.

**Architecture:** Add `Set` to the WorkflowAction enum with a `set` parameter block. The controller already applies node-set operations for Resume/Stop with a selector (`applyNodeSet` → `util.ApplySuspendedNodeSetOperation`); `Set` is one more `applyAction` case. The server's `SetWorkflow` switches from `util.SetWorkflow` (read-modify-write) to `performAction`, as #16920 did for the other four. `WorkflowResumeRequest` gains `outputParameters` so the UI drops its separate `set` call.

**Tech Stack:** Go (controller, server, CRD types with kubebuilder/CEL markers, gogo-proto API), TypeScript/React UI.

**Spec:** `docs/superpowers/specs/2026-12-16-workflowaction-set-design.md` (posted as https://github.com/argoproj/argo-workflows/issues/16741#issuecomment-7765521660). Base: `ff960772a` (#16920 merged). Read `docs/workflow-actions.md` and `workflow/controller/workflowaction.go` first.

## Global Constraints

- Action enum value: `Set`. Parameter block JSON field: `set`. Go types: `ActionTypeSet`, `SetAction`, field `WorkflowActionSpec.Set`, protobuf field number **5** (Retry will take 6).
- `set.nodeFieldSelector` required, non-empty. `set.phase` optional, one of `Succeeded`, `Failed`, `Error`. `set.message` and `set.outputParameters` optional. At least one of phase/message/outputParameters.
- Semantics identical to today's `node set`: applies only to active suspend nodes matching the selector, via `util.ApplySuspendedNodeSetOperation`. Message is set verbatim (no "Resumed by" suffix). No phase means the node stays suspended.
- Validation failures and apply failures → action `Failed` / reason `InvalidAction` → API `InvalidArgument` (today: `Internal`). No new reason constants.
- `SetWorkflow` API and `argo node set` keep their signatures and output (`workflow values set`).
- The minimal CRDs carry no schema/CEL, so the controller must validate everything the CEL rules enforce.
- Generated files are never hand-edited: run codegen in the devcontainer (`devcontainer up --workspace-folder <worktree>`, then `devcontainer exec --workspace-folder <worktree> sh -c 'make codegen -B'`). Host builds/tests: `KUBECONFIG=/dev/null go test ...`; add `GOFLAGS=-mod=mod` only if vendor complains.
- Commits: Conventional Commits + DCO sign-off (`git commit -s`), goimports with `-local github.com/argoproj/argo-workflows/`.

## Review Focus

1. **Message-only / outputs-only set leaves the node suspended**, and a later resume appends `; Resumed by WorkflowAction …` to the set message (existing e2e `cli_test.go` ~L2038 asserts `"Test message; Resumed by WorkflowAction"`). Test: Task 2 `TestActionReconciliationSetMessageKeepsNodeSuspended`.
2. **Set output with a `globalName`** is visible to a pod created in the same reconcile (the reason `applyNodeSet` calls `setGlobalOutputParameters`). Test: Task 2 `TestSetGlobalOutputVisibleInSameReconcile`.
3. **kubectl-created Set under the minimal CRDs** (no CEL): missing `set` block, empty selector, `phase: Running`, nothing to set → `Failed/InvalidAction`, never a panic or a silent success. Test: Task 2 `TestActionReconciliationSetInvalid`.
4. **Setting an already-set output twice**: second request fails and the API error text still contains `it was already set` (e2e asserts it). The server maps `status.message` through `actionFailureError` — Test: Task 3 `TestSetWorkflowFailureCarriesControllerMessage`.
5. **Resume with `outputParameters` but no selector** must be rejected by the server as `InvalidArgument` (the fake clientset has no CEL); an empty map must not be sent. Test: Task 3 `TestResumeOutputParametersRequireSelector`.

---

### Task 1: API surface (CRD type, Resume request field, validation helper) + codegen

**Files:**

- Modify: `pkg/apis/workflow/v1alpha1/workflow_action_types.go`
- Modify: `pkg/apis/workflow/v1alpha1/workflow_action_types_test.go`
- Modify: `pkg/apiclient/workflow/workflow.proto` (`WorkflowResumeRequest`)
- Modify: `workflow/creator/creator.go`
- Modify: `workflow/util/util.go`, `workflow/util/util_test.go`
- Regenerated: everything `make codegen -B` touches (proto/pb, openapi, swagger, CRDs, jsonschema, deepcopy, SDKs, `docs/fields.md`)

**Interfaces:**

- Produces:
    - `const ActionTypeSet WorkflowActionType = "Set"`
    - `type SetAction struct { NodeFieldSelector string; Phase NodePhase; Message string; OutputParameters map[string]string }` with JSON `nodeFieldSelector` (no omitempty), `phase,omitempty`, `message,omitempty`, `outputParameters,omitempty`; protobuf 1–4 (`phase` with `casttype=NodePhase`).
    - `WorkflowActionSpec.Set *SetAction` — `json:"set,omitempty" protobuf:"bytes,5,opt,name=set"`
    - `WorkflowResumeRequest.OutputParameters map[string]string` (proto: `map<string, string> outputParameters = 4;`)
    - `creator.ActionSet ActionType = "Set"`
    - `func ValidateSetOperation(nodeFieldSelector string, values SetOperationValues) error` in `workflow/util/util.go`

- [ ] **Step 1: Write failing tests**
    - `TestWorkflowActionUnmarshalSet` in `workflow_action_types_test.go`: unmarshal a `Set` action with `set: {nodeFieldSelector: displayName=approve, phase: Error, message: why, outputParameters: {approved: "false"}}`; assert `ActionTypeSet`, `NodeError`, `"why"`, `"false"`.
    - `TestValidateSetOperation` in `util_test.go`, table-driven:
        - `""` selector → error containing `use a node field selector`
        - `"displayName=approve"`, `{}` → error `set requires at least one of phase, message or outputParameters`
        - phase `Running` → error `Running is an invalid phase to set to`
        - selector `"a=b=c=="` (unparsable) → error
        - phase `Succeeded` / `Failed` / `Error` / message-only / outputs-only → nil

- [ ] **Step 2: Run, expect compile failure**
  Run: `KUBECONFIG=/dev/null go test -run 'TestWorkflowActionUnmarshalSet|TestValidateSetOperation' ./pkg/apis/workflow/v1alpha1/ ./workflow/util/`

- [ ] **Step 3: Implement**
    - Types: add the constant, `SetAction`, the spec field. Enum marker becomes `Suspend;Resume;Stop;Terminate;Set`. On `SetAction`: `+kubebuilder:validation:MinLength=1` on `NodeFieldSelector`, `+kubebuilder:validation:Enum=Succeeded;Failed;Error` on `Phase`, and type-level `XValidation:rule="has(self.phase) || has(self.message) || has(self.outputParameters)",message="set requires at least one of phase, message or outputParameters"`. On `WorkflowActionSpec` add two rules: `!has(self.set) || self.action == 'Set'` ("set parameters require action: Set") and `self.action != 'Set' || has(self.set)` ("action: Set requires set parameters"). Doc comments: say Set applies only to active suspend nodes; no phase leaves the node suspended.
    - `ValidateSetOperation`: the three messages above verbatim. The selector-missing message is today's `util.SetWorkflow` text: `'set' currently only targets suspend nodes, use a node field selector to target them`; the phase message is today's server text `%s is an invalid phase to set to`. Parse the selector with `fields.ParseSelector`.
    - Proto field, `creator.ActionSet`.

- [ ] **Step 4: Codegen in the devcontainer, then run the tests**
  Run codegen (Global Constraints), then the Step 2 command. Expected: PASS. Check `git status` shows regenerated CRDs containing the new rules under `manifests/base/crds/full/argoproj.io_workflowactions.yaml`.

- [ ] **Step 5: Commit** — `feat: add Set to the WorkflowAction API` (include all generated files).

---

### Task 2: Controller applies `Set`

**Files:**

- Modify: `workflow/controller/workflowaction.go` (`applyAction`)
- Test: `workflow/controller/workflowaction_test.go`

**Interfaces:**

- Consumes: `ActionTypeSet`, `SetAction`, `util.ValidateSetOperation` (Task 1); existing `woc.applyNodeSet(ctx, a, selector, util.SetOperationValues) (bool, error)`.

- [ ] **Step 1: Write failing tests** (use `actionTargetWf`, `newTestAction`, `getTestAction`, `withSuppliedOutput`)
    - `TestActionReconciliationSet`, table over phase `Succeeded`, `Failed`, `Error`: after `operate`, the `approve` node has that phase and message `"set it"`, `FinishedAt` non-zero, action `Succeeded`, `uid-…` in `AppliedActions`, workflow label `workflows.argoproj.io/action` = `Set` when the action carries it, `Status.Shutdown` none.
    - `TestActionReconciliationSetMessageKeepsNodeSuspended`: `set: {nodeFieldSelector: displayName=approve, message: "Test message"}` → node still `Running`, message `"Test message"`, action Succeeded; then a whole-workflow Resume action in a second operate yields message prefix `"Test message; Resumed by WorkflowAction"`.
    - `TestActionReconciliationSetOutputs`: with `withSuppliedOutput(wf, "approved-global")`, `outputParameters: {approved: "true"}`, no phase → node `Running`, `Outputs.Parameters[0].Value == "true"`, `ValueFrom == nil`, `Status.Outputs` has `approved-global=true`.
    - `TestSetGlobalOutputVisibleInSameReconcile`: copy of `TestResumeGlobalOutputVisibleInSameReconcile`'s `NodeFieldSelector` case using `set: {nodeFieldSelector: displayName=approve, phase: Succeeded, outputParameters: {message: hello}}`; next pod's args contain `hello`. (Or add a `set` column to that table — implementer's choice.)
    - `TestActionReconciliationSetInvalid`, table, each → action `Failed`, reason `InvalidAction`, `AppliedActions` empty, node still `Running`: `Set: nil` (message contains `requires set parameters`); empty selector; phase `Running`; selector only; selector matching nothing (`no suspend nodes matching`).

- [ ] **Step 2: Run, expect failures** — `KUBECONFIG=/dev/null go test -run 'TestActionReconciliationSet|TestSetGlobalOutput' ./workflow/controller/` (`unsupported action "Set"`).

- [ ] **Step 3: Implement** a `case wfv1.ActionTypeSet:` in `applyAction`: nil block → `fmt.Errorf("action: Set requires set parameters")`; build `util.SetOperationValues{Phase, Message, OutputParameters}` from the block; `util.ValidateSetOperation`; then `woc.applyNodeSet`.

- [ ] **Step 4: Run** the Step 2 command and `-run 'Action|Suspend|Resume'` on the package. Expected: PASS.

- [ ] **Step 5: Commit** — `feat(controller): apply Set WorkflowActions`.

---

### Task 3: Server — `SetWorkflow` and `ResumeWorkflow` via actions; remove the direct writer

**Files:**

- Modify: `server/workflow/workflow_server.go` (`SetWorkflow`, `ResumeWorkflow`)
- Test: `server/workflow/workflow_server_test.go`
- Modify: `workflow/util/util.go` — delete `SetWorkflow` and `updateSuspendedNode`
- Modify: `workflow/util/util_test.go` — delete `TestUpdateSuspendedNode` (its error cases are covered by `ApplySuspendedNodeSetOperation` tests and Task 2)
- Modify: `workflow/controller/engine_regression_r4_test.go:6205` — comment names `util.updateSuspendedNode`; point it at `ApplySuspendedNodeSetOperation`

**Interfaces:**

- Consumes: Task 1 types, `creator.ActionSet`, `util.ValidateSetOperation`; existing `s.actionTarget`, `s.performAction`, `actionRef`.

- [ ] **Step 1: Write failing tests** (pattern: `TestStopActionCarriesRequestParameters` — shorten `workflowActionTimeout`, expect `DeadlineExceeded`, then assert the created action)
    - `TestSetActionCarriesRequestParameters`: `SetWorkflow{NodeFieldSelector: "displayName=approve", Phase: "Error", Message: "m", OutputParameters:`{"approved":"true"}`}` → one action, `ActionTypeSet`, `Set` block equals those values (phase `NodeError`, map `{approved: true}`), labels actor `my-sub` and action `Set`.
    - `TestSetWorkflowInvalidRequest`, table → `codes.InvalidArgument` and **no action created**: phase `Running`; no selector; selector only; `OutputParameters: "not json"`.
    - `TestSetWorkflowFailureCarriesControllerMessage`: with the test's simulated controller (see `TestActionWatchOutcomes`), settle the action `Failed/InvalidAction` with message `cannot set output parameter 'message' because it does not use valueFrom.raw or it was already set` → error is `InvalidArgument` and its text contains `it was already set`.
    - `TestResumeActionCarriesOutputParameters`: `ResumeWorkflow{NodeFieldSelector: "displayName=approve", OutputParameters: {approved: "true"}}` → `a.Spec.Resume.OutputParameters["approved"] == "true"`.
    - `TestResumeOutputParametersRequireSelector`: outputs without selector → `InvalidArgument`, no action created. Also extend `TestResumeActionCarriesNodeFieldSelector` to assert `OutputParameters` is nil when none were given.

- [ ] **Step 2: Run, expect failures** — `KUBECONFIG=/dev/null go test -run 'TestSet|TestResume' ./server/workflow/`

- [ ] **Step 3: Implement**
    - `SetWorkflow`: `s.actionTarget` (replaces `s.getWorkflow` + `validateWorkflow`); JSON-decode `OutputParameters` as today; `util.ValidateSetOperation` → `InvalidArgument`; `performAction(ctx, wf, WorkflowActionSpec{WorkflowRef: actionRef(wf), Action: ActionTypeSet, Set: &SetAction{…}}, creator.ActionSet)`. Leave `OutputParameters` nil when the decoded map is empty.
    - `ResumeWorkflow`: outputs without selector → `InvalidArgument` (`outputParameters requires a nodeFieldSelector`, the CRD rule's text); pass `OutputParameters` into `ResumeAction` only when non-empty.
    - Delete `util.SetWorkflow`, `updateSuspendedNode`, `TestUpdateSuspendedNode`; drop now-unused imports; fix the r4 comment.

- [ ] **Step 4: Run** `KUBECONFIG=/dev/null go test ./server/workflow/ ./workflow/util/` and `go build ./...`. Expected: PASS / no output.

- [ ] **Step 5: Commit** — `feat(server): perform node set and resume outputs via WorkflowActions`.

---

### Task 4: UI resumes a suspend node in one request

**Files:**

- Modify: `ui/src/shared/services/workflows-service.ts` — `resume(name, namespace, nodeFieldSelector, outputParameters?: {[name: string]: string})` sends `{nodeFieldSelector, outputParameters}`; delete `set` (its only caller goes away).
- Modify: `ui/src/workflows/components/workflow-details/workflow-details.tsx` — `renderResumePopup` calls `resume` once with `'id=' + nodeId` and the parameters map (omit when `parameters` is empty); delete `updateOutputParametersForNodeIfRequired` and `getParametersAsJsonString`.

- [ ] **Step 1:** Make the change; `grep -rn "workflows.set(" ui/src` returns nothing.
- [ ] **Step 2:** Run `cd ui && yarn lint && yarn tsc --noEmit` (or the `ui/AGENTS.md` equivalents) and `yarn test` for any touched specs. Expected: clean.
- [ ] **Step 3: Commit** — `feat(ui): resume a suspended node with its output parameters in one request`.

---

### Task 5: Docs, feature file, e2e

**Files:**

- Modify: `docs/workflow-actions.md` — add `Set` to the action list (L5) and a `Set` example; delete the "still update the Workflow directly" sentences (L11, L106); RBAC text: `argo node set` and the UI resume need only `create`/`get`/`watch` on `workflowactions`.
- Modify: `docs/upgrading.md` (~L300) — replace the `node set` exception with: `SetWorkflow` / `argo node set` now create a `Set` WorkflowAction, need `create`/`get`/`watch` on `workflowactions` and no longer `update` on `workflows`; errors from it are now `InvalidArgument` rather than `Internal`; the five endpoints wait up to 30 s.
- Create: `.features/pending/workflow-action-set.md` (format of `.features/pending/workflow-action-crd.md`; Component: General; Issues: 16741).
- Modify: `test/e2e/workflow_action_test.go` — `TestSetViaAction`: submit `actionSuspendNodeWf`, `CreateWorkflowAction(Set{nodeFieldSelector: displayName=approve, message: "set by action"})` → Succeeded, node still Running with that message; then `Set{…, phase: Succeeded}` → workflow reaches Succeeded.
- The existing `test/e2e/cli_test.go` node-set test (~L2025–2056) must pass unchanged; it now exercises the Set action end to end.

- [ ] **Step 1:** Write docs, feature file, e2e test.
- [ ] **Step 2:** `make docs` (or in devcontainer) — clean, including spellcheck of the new text.
- [ ] **Step 3:** If the k3d stack is up (`KUBECONFIG=~/.kube/configs/k3d-k3s-default.yaml`), run `make TestSetViaAction` and the CLI node-set test; otherwise leave to CI and say so.
- [ ] **Step 4: Commit** — `docs: document the Set WorkflowAction`.

---

### Task 6: Pre-PR

- [ ] `make pre-commit -B` in the devcontainer; commit anything `lint --fix`/codegen changes.
- [ ] `KUBECONFIG=/dev/null go test ./workflow/... ./server/... ./pkg/apis/...` — only the known environmental failures (see memory) allowed.
- [ ] Open a draft PR from a fork branch per `docs/pull-requests.md` / `.github/pull_request_template.md`, referencing #16741 (and noting the addendum), with the AI declaration.
