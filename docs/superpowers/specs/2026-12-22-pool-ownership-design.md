# Pool ownership: a tenant's namespace holds only the operator's kind of pool

Issue: #971. It builds on the pools of #969 (`2026-12-22-delegated-routing-design.md`) and the traffic of #970.

## What is already refused

Asked of an API server holding the shipped tenant bundles and policies, before this change.

| Attempt | Tenant identity | Someone with wider rights | What it could do |
|---|---|---|---|
| Write an InferencePool | RBAC refuses | admitted | send a Gateway API gateway's requests to any Pod of the namespace, around the Go gateway |
| Write a pool under a deployment's name | RBAC refuses | admitted; the operator reports a conflict and adopts nothing | the same |
| Write an HTTPRoute, a GRPCRoute, a ReferenceGrant, a Service or an EndpointSlice | RBAC refuses | admitted | see below |
| Edit the operator's pool | RBAC refuses | admitted, undone within a minute | the same, for that minute |
| Name another tenant's pool in an InferenceDeployment | no such field | no such field | nothing |
| Select Pods of another namespace from a pool | the API has no way to say it | the same | nothing |
| Name a picker in another namespace | the API has no namespace there | the same | nothing |
| Route to a pool in another namespace | RBAC refuses | admitted, and it resolves only with a ReferenceGrant in the pool's namespace | one tenant's requests on the other's engines |

A product request reads no pool at all: the Go gateway sends it only to a ready engine of its own deployment (#970).
So what is open is a mistake or an overreach by someone with more rights than a tenant, and any wider role a tenant is given later.

## Decisions

| Case | Decision | Refused by |
|---|---|---|
| A pool in a tenant's namespace | Admitted only in the operator's shape, whoever writes it: it carries all four labels of the deployment it is named after, asks `<name>-epp`, fails closed, and has that InferenceDeployment as its controller and only owner, which no update may take off, exchange or add another in place of | new policy |
| A selector that reaches another deployment's Pods | Refused by the same rule, because the instance label must be the pool's own name | new policy |
| A route in a tenant's namespace to a pool in another | Refused, request mirrors included | new policy |
| A ReferenceGrant in a tenant's namespace | Refused when it opens InferencePools or Services, so a route from any other namespace cannot resolve; other kinds pass | new policy |
| A pool of the retired `inference.networking.x-k8s.io` group | Refused: the operator writes none, and its selector has another form | new policy |
| A route inside the tenant's own namespace | Not judged: it crosses no tenant, and only administrators can write one | — |
| A namespace without the tenant label | Not judged | — |
| Pools from before the policy | Kept until written again; deleting one is always admitted, and so is an update that only takes owner references or finalizers off | — |

**Policies, not a webhook.** `config/policy/tenant-pool-ownership.yaml` holds three ValidatingAdmissionPolicies, for pools, routes and grants, since everything it compares is in the object and its namespace. They run inside the API server, so there is no server of ours to be down. `failurePolicy: Fail` covers the one failure left, an expression that cannot be evaluated: a pool that cannot be judged is refused. That stops new pools and never touches serving, because existing pools and the Go gateway do not pass through admission. If the policies themselves are missing, RBAC still stops tenants, the operator still restores its own pools, and Argo CD puts the policies back.

**A shape, not a list of identities.** The policy does not ask who writes. A list of allowed writers differs by cluster and would shut out whoever it missed. A pool written by hand in the operator's exact shape does what the operator's own does. CEL cannot check that the owner's UID is real, but a pool whose owner does not exist is removed by the garbage collector.

**Letting go is not judged, whatever else is.** One kind of update passes unjudged on all three policies: it takes owner references or finalizers off, or stops a reference from blocking its owner, and leaves spec, labels and annotations as they were. Refusing it would hold an object from before the policy, or its owner, in deletion forever. Who writes such updates was read in the Kubernetes 1.36 sources:

- The garbage collector takes an owner's reference off a live object after an orphaning delete, and off one that has another owner left. To break a circle it sets `blockOwnerDeletion` to false. It takes `foregroundDeletion` and `orphan` off the object being deleted.
- The API server puts those two finalizers on as part of the delete, which is no update to admission.
- The namespace controller deletes what a namespace holds and writes to none of it.
- The operator puts no finalizer on a pool.

An object being deleted gets the same exception and no wider one, because a finalizer can keep it serving for as long as it likes. What was wrong stays wrong, and any other update is judged. A pool from before the policy that something else controls is changed only by making it its own deployment's again. After an orphaning delete a pool may be changed without a controller, and a deployment of its name may take it back.

**Whose tenant.** A pool belongs to the tenant named on its namespace, `platform.lkhun9311.github.io/tenant`, which only administrators write. The label of the same name in the selector holds the namespace, which is what the operator puts on Pods, and the policy compares it with the namespace.

**The marker of #960 is not needed.** The issue lists it as a dependency. That marker says which program may release a model on an InferenceDeployment. A pool's owner is already stated twice: its controller reference names the deployment by UID, and its namespace names the tenant.

**The picker's scope** needs no change: its RoleBinding reads one namespace and its arguments name one pool.

## Limits

An administrator can delete the policy or relabel the namespace. A Gateway API gateway in front of a valid pool still bypasses the Go gateway's keys, limits and metering; the policy decides which engines it reaches, not whether it may exist.
