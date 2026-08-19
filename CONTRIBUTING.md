Guidelines for contributing to the Infinispan Operator
====

Contributions from the community are essential in keeping the Infinispan Operator strong and successful.

This guide focuses on how to contribute back to the Infinispan Operator using GitHub pull requests.

## Legal

All original contributions to the Infinispan Operator are licensed under the
[ASL - Apache License](https://www.apache.org/licenses/LICENSE-2.0),
version 2.0 or later, or, if another license is specified as governing the file or directory being
modified, such other license.

All contributions are subject to the [Developer Certificate of Origin (DCO)](https://developercertificate.org/).

## Getting Started

If you are just getting started with Git, GitHub and/or contributing to the Infinispan Operator there are a
few prerequisite steps:

* Make sure you have a [GitHub account](https://github.com/signup/free)
* [Fork](https://help.github.com/articles/fork-a-repo/) the
  Infinispan Operator [repository](https://github.com/infinispan/infinispan-operator).
* Install [Go](https://go.dev/doc/install) (see `go.mod` for the required version)
* Install [Make](https://www.gnu.org/software/make/)
* Have access to a Kubernetes or OpenShift cluster for E2E testing

## Building

```shell
make manager
```

## Running Tests

```shell
# Unit tests
make test

# Lint
make lint

# E2E tests (requires a running cluster)
make infinispan-test
make cache-test
```

## Create a topic branch

Create a "topic" branch on which you will work. The convention is to name the branch
using the issue number. If there is not already an issue covering the work you
want to do, create one. Assuming you will be working from the main branch and working
on issue 1234:

```shell
git checkout -b 1234/my-feature origin/main
```

## Code

Code away...

After modifying CRD types, always run:

```shell
make manifests    # Regenerate CRD YAML, RBAC, webhooks
make generate     # Regenerate deepcopy methods
```

## Commit

* Make commits of logical units.
* Be sure to start the commit messages with the issue number you are working on, in the format `[#1234] Summary`. This allows easy cross-referencing on GitHub.
* Avoid formatting changes to existing code as much as possible: they make the intent of your patch less clear.
* Make sure you have added the necessary tests for your changes.
* Run the tests to assure nothing else was accidentally broken:

```shell
make test
make lint
```

_Prior to committing, if you want to pull in the latest upstream changes (highly
appreciated by the way), please use rebasing rather than merging. Merging creates
"merge commits" that really muck up the project timeline._

```shell
git pull --rebase upstream main
```

## Use of Generative AI

Generative AI tools may be used to assist in writing code, tests, or documentation, provided that you fully understand every change you submit. The goal is to keep the Operator's code consistent and high-quality while respecting reviewers' limited time.

If you use generative AI to assist with your contribution, all the following are required:

* You understand the change. You must be able to explain what your code does and why. Submitting AI-generated code you do not understand is not acceptable.
* You engage with review feedback. You are expected to respond to questions and comments from reviewers. If you use AI to help draft responses, you must edit and proofread them to ensure they are accurate and address the reviewer's point.
* You can revise the code yourself. If a reviewer requests changes, you are responsible for addressing them, even if your AI tool is unable to produce a suitable fix.
* You disclose AI agents usage. Include a note in the PR description indicating the usage of AI agents for generating complete solutions from a prompt (i.e. you do not need to mention a simple AI autocomplete). This helps reviewers calibrate their review.
* You ensure licensing compliance. All generated code must be released under the Apache License, Version 2.0, the same license as the Infinispan Operator. You are responsible for verifying that the tools you use do not introduce additional licensing restrictions.

## Logging Conventions

The operator uses `logr.Logger` from controller-runtime. Follow these conventions for consistent, useful logs.

### Logger source

In `Reconcile` methods and anything called from them, always use `log.FromContext(ctx)`:

```go
import "sigs.k8s.io/controller-runtime/pkg/log"

func (r *FooReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    logger := log.FromContext(ctx)
}
```

The context logger already includes `namespace`, `name`, `controller`, and `reconcileID` — never add these manually. Pipeline handlers use `ctx.Log()`.

Use `r.setupLog` only in `SetupWithManager` (setup-time logging).

### Log levels

| Level | Use for | Example |
|-------|---------|---------|
| `Error(err, msg)` | Real errors requiring attention, always with a non-nil `error` | `logger.Error(err, "Failed to create StatefulSet")` |
| `Info` / `V(0)` | Production-visible **lifecycle milestones**: cluster coming up/down, upgrades, graceful shutdown, deployment progress | `logger.Info("Created StatefulSet", "statefulSet", name)` |
| `V(1)` | Development diagnostics: routine child-resource create/update/delete, lifecycle, lookups, no-op paths, waiting messages | `logger.V(1).Info("Waiting for cluster to form")` |
| `V(2)` | Deep debugging: raw configs, unconditional per-reconcile snapshots, per-pod iteration details | `logger.V(2).Info("Remote store configuration", "config", cfg)` |

This project deliberately uses a **compressed `V(0)`/`V(1)`/`V(2)` scale**. Kubernetes and controller-runtime use a wider `V(0)`–`V(5)` convention (controller-runtime logs reconcile lifecycle at `V(5)`), so `V(2)` here is our deepest level and maps onto what the wider ecosystem would spread across `V(2)`–`V(5)`. Do not introduce `V(3)` or higher.

**V(0) vs V(1) for resource mutations.** Routine child-resource CRUD (Services, Secrets, ConfigMaps, RBAC, ServiceMonitor, …) is logged **automatically at V(1)** by the central `Resources()` layer as `Created/Updated/Deleted resource` with `kind` + `resource` fields — do not add your own log for these. Reserve **V(0)** for the handful of lifecycle milestones a production admin should see (the primary StatefulSet, rollout progress, well-formed, upgrade steps). When a call site needs its own more descriptive milestone message, pass `pipeline.SkipLog` to the `Resources()` call to suppress the generic V(1) line and avoid double-logging.

**Avoid unconditional and no-op logs at V(0)/V(1).** A log that fires every reconcile regardless of state (e.g. logging "Updated X" when `CreateOrUpdate` returned `OperationResultNone`) is noise — guard it on the actual result/change, or drop it to V(2).

### Field keys

Keys you add must be **lowercase camelCase**: `"pod"`, `"statefulSet"`, `"memoryLimit"`. Never dotted (`"Pod.Name"`), spaced (`"Secret Name"`), or capitalized (`"Namespace"`).

Exception — **framework-injected fields**. controller-runtime's default logger adds the reconcile target as a field keyed by its *Kind* with a `NamespacedName`-style value (e.g. `"Infinispan": {"name":"x","namespace":"y"}`), alongside flat `namespace`/`name`. That capitalized Kind key is controller-runtime's own convention; it is expected and not something we rename. The lowercase-camelCase rule governs the keys **we** add.

### Console vs JSON output

The log format is selected by `INFINISPAN_OPERATOR_LOG_FORMAT` (`console` by default, `json` for production). To keep **console** output readable, a wrapping encoder (`consoleFieldTrimmer` in `log_encoder.go`) drops context fields that are redundant for a human at a terminal — `controllerGroup`, `controllerKind`, and the reconcile-target reference keyed by its Kind (e.g. `"Infinispan": {name, namespace}`, which duplicates the flat `namespace`/`name`) — and truncates `reconcileID` to its first segment.

**`json` output is never trimmed** — it carries the full field set for log aggregators. So don't rely on a field's absence in console output, and don't remove the context fields at the source (they're needed in JSON); the trimming is a console-only presentation concern.

### Message format

- No `fmt.Sprintf` — use structured key-value pairs instead
- No decorative delimiters (`"+++++"`, `"-----"`)
- Messages describe what happened, not Go expressions
- Capitalize the first word (sentence case), e.g. `"Created StatefulSet"`, `"Infinispan cluster is well-formed"`. This matches the existing messages and the surrounding Kubernetes/controller-runtime ecosystem
- No trailing periods or exclamation marks

### Either log or return an error, never both

If an error is returned (or requeued), controller-runtime logs it. Adding `log.Error` before returning causes double-logging. Pick one:
- **Return the error** (preferred) — wrap with `fmt.Errorf` for context
- **Log and handle** — log the error, then recover or return nil

### WithName

Use lowercase camelCase: `WithName("gossipRouter")`, not `WithName("GossipRouter")`.

## Submit

* Push your changes to a topic branch in your fork of the repository.
* Initiate a [pull request](http://help.github.com/send-pull-requests/).
* Cross-reference the issue number in the pull request description.
