# Schedule and charge quota by the GPU class a job names (2026-12-30)

Issue #1191.

## Question

A training job names a GPU class and nothing uses the name.
Can the class decide both where the job runs and which quota it spends, without changing what today's policies admit and without breaking clusters whose nodes carry no class label?

## What exists

| Piece | Today |
|---|---|
| `spec.gpuClass` on MLTrainingJob | Required with `gpuCount > 0` by `config/policy/gpu-workload-static.yaml`, read by no renderer. |
| `BuildJob` | Asks for `nvidia.com/gpu` only. The termination canary hashes its template. |
| `config/kueue/resourceflavor.yaml` | One flavor `gpu` with an empty spec. About fifty harness scripts and the EKS overlay apply it. |
| GPUQuotaPolicy | One `limits.gpuCount`, written as the nominal quota of flavor `gpu` in the tenant ClusterQueue. |
| Kueue | The cluster runs v0.18.3 (`config/kueue-controller`), go.mod carries v0.20.7, both through `kueue.x-k8s.io/v1beta1`. |

Read in both Kueue versions (`pkg/scheduler/flavorassigner/flavorassigner.go`, lines 971-997 and 1000-1024):
a flavor is refused for a pod set that does not tolerate one of the flavor's `nodeTaints`, and it is refused when the pod set's node selector disagrees with the flavor's own `nodeLabels` keys.
On admission Kueue copies the flavor's `nodeLabels` into the Pod's node selector (`pkg/podset/podset.go`).
`pkg/controller/core/workload_controller.go` has no step that evicts an admitted workload when its ClusterQueue stops listing the flavor, and the cache keeps charging the old flavor key, which no current quota reads.

## Decision

One key, `platform.lkhun9311.github.io/gpu-class`, in package `internal/gpuclass`.

1. **Flavors define the classes.**
   A class flavor is named `gpu-<class>`, carries `nodeLabels: {key: <class>}` and `nodeTaints: [{key, <class>, NoSchedule}]`.
   A flavor that tolerates that taint itself is not taken, because Kueue would then give it to any job.
   `gpuclass.Of` reads one flavor and `gpuclass.Known` lists the cluster's, and the webhook and the policy controller both call them, so there is no second list to drift.
   `config/kueue/resourceflavor.yaml` gains `gpu-a10g`, `gpu-l40s` and `gpu-t4`, the three classes the repository uses, and keeps `gpu` unchanged.
2. **The operator states the class as a toleration, and Kueue writes the node selector.**
   `BuildJob` adds a toleration for the class taint when the job asks for a device and names a class.
   Kueue can then give the job only the flavor of its class, and copies that flavor's node label into the Pod.
   The charged class and the placed class cannot differ, because both come from the one flavor Kueue assigned.
   A toleration is harmless on a node without the taint, so a job under the old `gpu` flavor runs where it ran before.
3. **Limits for each class.**
   `limits.classes` is a list of `{class, gpuCount}`.
   With it the ClusterQueue lists one flavor quota for each class, sorted by class, and no `gpu` flavor.
   Without it the ClusterQueue is byte for byte what it was.
   `limits.gpuCount` must equal the sum of the class counts, so every reader of the plain number stays true.
   `limits.classes` needs `trainingQuota`, because only the Kueue ledger can count by class.
4. **Unknown class.**
   The MLTrainingJob webhook refuses, on create and on a change of class, a class that `gpuclass.Known` does not return, and the message lists the known ones.
   A read error refuses the write.
   A policy naming a class without a well formed flavor is `Degraded` with reason `GPUClassUnknown` and its ClusterQueue is left as it was.
5. **Changing flavors under running workloads.**
   Kueue does not evict on a flavor change and stops counting the old flavor against the new quotas.
   So the choice between the plain limit and class limits is fixed at creation, as `trainingQuota` is, and a class cannot be taken out of the list, only set to 0.
   A class at 0 cannot borrow another tenant's idle cards either.
   Counts may change and classes may be added.
   A ResourceFlavor in use cannot be deleted (Kueue holds a finalizer), and editing its labels moves only workloads admitted afterwards.
6. **Borrowing and preemption.**
   Kueue keeps quota by flavor, so a class never borrows from another class and never preempts a workload of another class.
   Inside one class the cohort rules stay as they are: a tenant may borrow another tenant's idle quota of that class and the owner reclaims it by preemption.

## Rejected

| Alternative | Why not |
|---|---|
| The operator renders a node selector for the class | The scheduler enforces it under the old `gpu` flavor too, where no node has the label, so every existing harness and the paid EKS sessions would leave their Pods Pending. It also puts a selector matching no node into the canary's probe Pod. |
| Render the selector only when the job's queue has class flavors | `BuildJob` must stay a pure function of the job, because the canary hashes it without a cluster. |
| Replace `gpu` with class flavors for every policy | A plain limit of four would become four of each class or need a guessed split, and neither is what the policy admitted. |
| A Go list of known classes | A second list beside the flavors, which is the disagreement to avoid. |
| A ClusterQueue for each tenant and class | The job's queue and its class could then disagree, and the tenant would hold more objects for the same rule. |
| A unit test that runs Kueue's flavor assigner | Importing `sigs.k8s.io/kueue/pkg/scheduler/flavorassigner` adds twelve modules to go.mod, `k8s.io/kubernetes` among them, for one test. |

## Failure cases

| Case | Outcome |
|---|---|
| Class flavor without node labels | `gpuclass.Of` returns an error: the class is unknown to the webhook, the policy is Degraded, and the test on the shipped file is red. |
| Class limits, job names a class the policy does not list | No flavor of the queue is tolerated, so the workload waits and Kueue's message names the taint. |
| Class limits, Pod with no class (serving Pods carry the queue label and no toleration) | It fits no flavor and waits. |
| Nodes of a class not labelled | Admitted Pods stay Pending on the selector, which is visible. |
| Plain and class policies over the same nodes | Two ledgers count the same cards. |
| Kueue or its CRDs absent | The webhook cannot list flavors and refuses GPU jobs that name a class. |

## What would refute this

- A job tolerating only class A admitted on the flavor of class B.
- Usage of class A lowering what class B admits.
- A policy with a plain limit rendering a different ClusterQueue than before.
- An MLTrainingJob with an unknown class stored.

## Tests

| Acceptance | Where |
|---|---|
| Full class waits, other class free | `hack/gpu-class-kind.sh` on two labelled workers, which needs a running Kueue. A unit test applies Kueue's taint rule, through the helper Kueue calls, to the shipped flavors and `BuildJob`'s Pod: a job is offered the flavor of its class and the plain one, and no other. |
| One class does not take from the other | The same kind script; the unit test above shows the flavors are separate, and Kueue keeps quota by flavor. |
| Unknown class refused | Webhook unit test and envtest through the API server. |
| Old policy admits the same | Unit test pinning the rendered ClusterQueue spec, envtest on a stored policy. |
| Node labels out of a flavor | Test over `config/kueue/resourceflavor.yaml` and `gpuclass.Of`. |

## Limits

- Under a plain limit nothing changes: the class still does not place the job and four still means four of any kind.
- Serving Pods get no class toleration here, so a namespace with class limits admits no serving Pods until inference deployments carry their class.
- The taint is an admission key only; nodes are not tainted, so a Pod that bypasses Kueue is not kept off a class by this change.
- No unit test runs Kueue's quota arithmetic: that a full class waits and that classes do not share quota is shown only by the kind script, which passed once with simulated cards (`results/2026-12-30-gpu-class-kind`).
- Kueue v0.18.3 and v0.20.7 were compared by reading their flavor assigner, not by running both.
- Nothing labels nodes: on EKS the node groups need the class label, which is a change to the infrastructure code and is not made here.
- A flavor in use can be edited out of shape, because Kueue accepts that.
  The policy controller watches the flavors and then stops the queue's new admissions with `stopPolicy: Hold`, so a job of another class can be admitted only until that write.
  The queue starts again when the flavor is whole, unless a person had stopped it.
- Every GPU job's Pod template changes by one toleration, so the termination canary must be taken again.
