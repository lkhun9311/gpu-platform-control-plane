# Node maintenance design

- Date: 2027-01-02
- Issue: #1243
- Code: `services/control-api`, package `maintenance`
- State: built and off by default; what is verified is listed at the end

## Question

How does a GPU node leave service for planned work and come back, when the service that drives it can die at any step?

The operator already takes a node out for a fault.
This design is about work that a person plans, such as a driver update.

## Decisions

### 1. The request is a row and a loop makes the cluster match it

A call that did the whole drain would hold a connection for as long as the slowest Pod takes to leave, and a restart would lose it.
The call therefore writes one row in PostgreSQL and answers.
A loop reads the open rows, does one step for each and moves the row with a compare-and-set on its version.
Each step can be done twice with the same result, so a restart repeats at most one step.

Rejected: a Kubernetes custom resource with a Go controller.
It would fit the operator, and the record would then live in the cluster whose nodes are being repaired.
The control API already keeps the audit log and the accounts that the request needs.

### 2. A taint of its own and not a cordon

`spec.unschedulable` is one boolean with no owner.
Whoever lifts it also lifts what another system set for another reason.
The workflow sets the taint `platform.lkhun9311.github.io/maintenance` with the maintenance's id as its value and effect `NoSchedule`.
It removes a taint only when the value is that id.
The operator's two taints and a cordon by hand stay as they are.

Cost: a Pod that tolerates every taint can still be placed on the node.
The drain runs on each pass, in maintenance too, so such a Pod is evicted again and reported.

### 3. No lock around calls to the cluster

Two replicas may work on one row at the same time.
A lock held in the database does not stop a replica that stalls and then sends its patch.
Three conditions on the calls themselves are used in its place.

- The taint patch names the node's `uid` and `resourceVersion`, so it fails when the node changed or is another one.
- The eviction names the Pod's `uid`, so a new Pod of the same name is not evicted.
- The row moves only from the version that was read, so one replica's transition wins.

One case is left: a stalled replica sets the taint after another one has closed the row, when nothing else changed the node in between.
Each pass therefore removes maintenance taints whose id belongs to a closed row.
An id that the database does not know is left alone and shown, because the database may be the one that lost data.

### 4. The return is checked

A node is given back when the checks below have held without a break for the settle time, 60 seconds unless set.
The time is longer than the 40 seconds (`node-monitor-grace-period`, 50 seconds since Kubernetes 1.32) for which a dead node can still read as Ready.

- The node is Ready.
- It offers at least the GPUs that the request expects.
- It has neither of the operator's fault taints.

A failed check keeps the node out and names the reason.
The time starts again after a pause of more than half the settle time between two looks, because nobody knows what held while no replica ran.
A node that lost the taint was open for work, so it counts as one that fails a check.
The checks are read once more before the taint goes, and a node that fails them then goes back to `VERIFYING`.
The same holds when the taint is already off and the row is not closed yet.
These checks read what the cluster reports, and no GPU work is run.

## States

```
REQUESTED -> BLOCKING -> DRAINING -> IN_MAINTENANCE -> VERIFYING -> RETURNING -> RETURNED
    |            |           |
    |            +-----------+--> CANCELLING -> CANCELLED
    +-----------------------------------------> CANCELLED

any open state -> ABANDONED   (the node is gone or was replaced)
```

| State | What the loop does | Leaves when |
|---|---|---|
| `REQUESTED` | nothing | fewer nodes are out than the limit, oldest request first |
| `BLOCKING` | sets the taint | the taint is on the node |
| `DRAINING` | evicts Pods | no Pod is left that has to go |
| `IN_MAINTENANCE` | keeps the taint and evicts what arrives | a person says that the work is done |
| `VERIFYING` | keeps the taint and runs the checks | the checks held for the settle time |
| `RETURNING` | removes the taint | the taint is off |
| `CANCELLING` | removes the taint | the taint is off |

`RETURNING` is a state of its own so that the decision is stored before the taint goes.
Without it a crash between the two would put the taint back on a node that was already returned.

A request that still waits is cancelled at once, because its node was never touched and must not count as one that is out.
A cancel is refused from `IN_MAINTENANCE` on.
By then somebody may have opened the machine, and the way back goes through the checks.

## Requirements

Each one is written as a trigger and a response, and the number is used by the tests.

| | Requirement |
|---|---|
| R1 | WHEN a request repeats an idempotency key with the same content, the service SHALL answer with the maintenance that the key made. |
| R2 | IF a request repeats an idempotency key with other content, THEN the service SHALL refuse it. |
| R3 | IF a node has an open maintenance, THEN the service SHALL refuse a second one and name the open one. |
| R4 | WHILE as many nodes are out as the limit allows, the service SHALL leave further requests in `REQUESTED`. |
| R5 | WHEN a maintenance enters `BLOCKING`, the service SHALL set its own taint and keep every other taint. |
| R6 | WHILE draining, the service SHALL remove Pods only through the eviction API. |
| R7 | The service SHALL leave DaemonSet Pods, mirror Pods and finished Pods on the node. |
| R8 | IF a Pod has no controller, THEN the service SHALL leave it and name it as what blocks the drain. |
| R9 | IF a disruption budget refuses an eviction, THEN the service SHALL name the Pod, go on with the others and try again on a later pass. |
| R10 | WHILE a maintenance is open, the service SHALL put its taint back when somebody removed it or changed its effect. |
| R11 | WHEN the checks have held for the settle time, the service SHALL remove its taint, and IF a check fails, THEN it SHALL start the time again and name the check. |
| R12 | IF the node is gone or has another `uid`, THEN the service SHALL close the maintenance as `ABANDONED` and change nothing on the node. |
| R13 | WHEN the service stops at any point and starts again, the maintenance SHALL reach the same end. |
| R14 | WHILE two replicas run, each transition SHALL be recorded once. |
| R15 | IF a closed maintenance's taint is on a node, THEN the service SHALL remove it. |
| R16 | The service SHALL let only a platform administrator read nodes or maintenances and change them. |
| R17 | WHEN a person requests, completes or cancels a maintenance, the service SHALL write the audit entry in the same transaction. |
| R18 | The cluster SHALL refuse a change of a node by the service's account that is anything other than the maintenance taint. |
| R19 | WHERE the feature is not turned on, the service SHALL call the cluster for none of this and refuse the requests. |

## Interface

| Call | Answer |
|---|---|
| `GET /api/v1/nodes` | nodes with GPUs, readiness, schedulability, taints and the open maintenance |
| `POST /api/v1/node-maintenances` with `Idempotency-Key` | 202 with the maintenance |
| `GET /api/v1/node-maintenances` | the newest 100 |
| `GET /api/v1/node-maintenances/{id}` | one with its steps |
| `POST /api/v1/node-maintenances/{id}/complete` | 202; the same answer when repeated |
| `POST /api/v1/node-maintenances/{id}/cancel` | 202; the same answer when repeated |

The request names the node, the reason and optionally the GPUs to expect.
The default is the capacity that the node reports at the request.
A node that already lost its GPUs reports none, so for that one the number has to be given.

## Limits

- The limit counts nodes that this service took out.
  A node that the operator took out for a fault is not counted.
- A replica that stalls between reading the row and sending an eviction can evict one Pod after a cancel.
- A training job's Pod is evicted like any other, and what it loses depends on its checkpoints.
- Data in an `emptyDir` volume goes with the Pod.
- There is no time limit on a drain.
  What holds it is shown, and a person decides.

## Verified

| Where | What | Result |
|---|---|---|
| Database and a cluster in memory | R1 to R5, R7 to R15, R17, R19 | `MaintenanceReconcilerTest`, 28 tests |
| The same, 150 random sequences | the service dies or a second replica runs a whole pass at any write | each maintenance ends once and no taint is left |
| A stand-in for the apiserver | R5, R6, R7 and how its answers are read | `KubernetesNodesTest`, 9 tests |
| REST | R16 and wrong requests | `NodeMaintenanceApiTest`, 3 tests |
| A real apiserver | R18, and that a patch of a changed or replaced node is refused | `internal/controller/node_maintenance_policy_test.go`, 4 specs |
| kind with three workers | the whole flow with a kill in the drain, a stopped kubelet and two replicas | 36 of 36 checks, `hack/node-maintenance-kind/runs/20270101T235939Z` |

In the kind run the service called a node with a stopped kubelet not Ready 52 seconds after the stop.
The settle time of 60 seconds leaves 8 seconds there, so a cluster with a longer node grace period needs a longer one.
Three earlier runs of the same script, which are not kept, took 47, 49 and 51 seconds.

The GPUs of the kind run are numbers in the nodes' status.
No GPU node has gone through this yet.
