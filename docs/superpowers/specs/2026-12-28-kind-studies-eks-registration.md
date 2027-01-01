# The studies that ran only on kind, repeated on EKS: registration

Issue #1158, starting with the metering of three gateway replicas from #1145.
Status: **run on EKS on 2026-12-31, and all four predictions held**; [the result](../../../results/2026-12-31-metered-replicas-eks/README.md).
A paid session on 2026-12-29 had ended before the first cell; [the runs](#runs) say why.
It was changed once on 2026-12-28, before any cell ran on EKS, after a code review; [the last section](#what-changed-before-any-run) says what and why.
Any change to a prediction, a bound, a rule or the order after the first paid cell is an amendment and is written as one.

## The question

**When a metered gateway replica is replaced on another node, does it get its ledger volume back, how long does that take, and is every request that completed on exactly one invoice?**

The kind run of [the metered replicas](2026-12-28-meter-every-replica-design.md) passed its seven cells on one node.
kind's volumes are directories of that node, so no volume could follow a Pod, and that run says nothing about it.

## Setting

| Part | Value |
|---|---|
| Cluster | one EKS cluster that the session creates and destroys |
| Nodes | two `t3.large`, no GPU, On-Demand or Spot as the approval names; on Spot nothing is built when an hour of one costs more than its On-Demand price of $0.104 |
| Volumes | EBS `gp3` through the CSI driver, 10 GiB for each replica's ledger |
| Gateway | three replicas of `config/gateway-ha-metered` with Redis, built from the session's commit |
| Engine | the repository's CPU stub |
| Load | the kind run's own: eight clients inside the cluster that stream answers one after another |

**An EBS volume belongs to one availability zone, and only a node of that zone can take it.**
Both nodes of this cluster are in one zone, because its node group has one subnet.
So a move here is to another node of the same zone, and the result covers no other case.
If the zone were lost, or had no other node with room, the replica would wait for one, and this run does not measure that.
The runner writes down the zone of every node and every volume before the first cell.

**The cluster declares no default StorageClass.**
The repository's own class is not marked as the default, and it leaves when Argo CD's applications are cleared.
The session therefore checks the storage before it makes the stack:

1. Two Ready nodes in one zone must have the EBS driver.
2. If there is no default class, the session makes one that binds when a Pod is placed and deletes its volumes.
   A default class of another kind, or two of them, ends the session.
3. One claim must get a volume that a Pod can write to.

When one of these fails, nothing is measured and the cluster is destroyed.

**Spot can take a node away at any time.**
The runner records both nodes before and after every cell: their identity, whether they take Pods, and since when they are Ready.
A cell is no result when they are not the same two nodes without a break, because the loss of a node disturbed it and not its own fault.
That holds for a cell that would have failed too, and what it saw of the bills still counts for the other cells.

## The cells, in order

| Cell | What happens | Limit |
|---|---|---|
| `steady` | nothing | 420 s |
| `move-1`, `move-2`, `move-3` | the node of `gateway-1` is closed, the Pod is deleted with one second of grace, and the node is opened again when three replicas are ready | 1020 s each |
| `kill` | the container of `gateway-1` is killed in place | 660 s |
| `replace` | `gateway-1` is deleted and may come back anywhere | 600 s |
| `volume-lost` | `gateway-2` loses its volume while nothing reads it | 780 s |
| `roll` | all three are restarted one after another | 1200 s |
| `scale-down` | the third replica is removed | 780 s |
| `after` | nothing, with two replicas | 420 s |

The moves come first after the calm cell, because they are what only this run can answer.
A cell is ended at its limit, and no later cell starts, because the stack is then in a state nobody vouches for.
A cell that could not end before the session's own limit is not started.

## The predictions, and what refutes each

| # | Prediction | Refuted by |
|---|---|---|
| 1 | A replaced replica gets its ledger volume back on another node | one move after which the cluster was read at 600 s or later and that replica was not ready as a new Pod, while another node could take it |
| 2 | It is ready within 120 s of the deletion, each time | one move that takes longer, or that never ends |
| 3 | Every completed request is on exactly one invoice, except those whose row a cell destroys on purpose | one completed request on no invoice, or on two, in any cell |
| 4 | The seven cells of the kind run end as they did on kind | one of them that fails |

One counterexample refutes a prediction.
A prediction holds only when every cell it speaks about has a result.
The run fails when a cell fails or a prediction is refuted.
Otherwise it is no result when a cell or a prediction has none, and it passes only when all four predictions hold.
**The 120 s are a guess made before any run**, from the expectation that a volume which was unmounted cleanly moves in tens of seconds.
The wait is 600 s because Kubernetes takes a volume away from a node that did not unmount it only after six minutes.
Three moves show whether it works and roughly how long it takes, and they are too few for a percentile.

## What is measured, and by which clock

- The time of a move is from the request to delete the Pod to the new Pod's `Ready`, both from the cluster's own records in whole seconds.
- The steps between them are the new Pod made, placed and started, from the same records.
- When the volume left one node and reached the other has no time in the cluster's records, so it is the reader's.
- The reader is one process with two watches that stay open: the gateway's Pods, and every volume attachment.
  It starts no process per reading.
  It writes when it saw each change beside the time the cluster gave, and its delay is reported with each move.
  A reader whose watch of the Pods is cut before the new Pod is ready takes away the times of that move.
  One that missed a step of the volume takes away the volume's steps only, and neither stops anything.
- The runner's clock and the cluster's are compared at the start and the end of every cell.
  If they may be more than one second apart, the cell is no result.
- An invoice is judged by the kind run's own scorer from the clients' own record of the requests that ended whole.

## Evidence and stopping

- Every cell's files are on the operator's machine when it ends, and are sealed with their digests before the next one starts.
- A cell that is cut keeps what its clients had written.
- Missing evidence is no result, and it is never counted as a pass.
- A study that fails or is cut does not lose the ones before it.
  The next study starts only when the stack of the one before is gone.

## Ending the session

- The namespaces of the study are deleted while the driver still runs, and every volume that a claim ever had is shown to be gone by asking EC2 for it.
- After the cluster is destroyed, a volume that outlived it is deleted only when it is proven to be this session's, and that it is gone is checked too.
  Its ID and its PersistentVolume must be on the record that was read from this cluster while it was up, and the volume must carry that PersistentVolume's name.
  It must also carry the cluster's own tag when the running EBS driver says that it writes one.
- A volume that only looks related is named for a person and is never deleted, and when the record cannot be read nothing is deleted.
- The session's own count of everything left in the region follows.

## Time and cost

The least time to live is 296 minutes, which is the sum of every limit.
With 40 minutes for a destroy by the watchdog, a session in which every limit is reached costs at most $2.50 by the prices in this repository, and the cap is $3.
That figure counts the nodes at the On-Demand price, which is also the most the session accepts for Spot.
Four prices are not known and are not in that figure: surplus CPU credits of the `t3` nodes, the control plane's logs, the encryption key and the image registry.

## The rehearsal a paid run needs

`hack/meter-replicas/rehearse-eks-path.sh` runs the study for free on a kind cluster, from the state in which a session hands its cluster over.
The session refuses to build anything unless a committed record of it passed.

| The record must | Why |
|---|---|
| be of the same source | the digest covers what the images are built from, what is applied and every script, so a later change needs a new rehearsal |
| start from what Argo CD leaves now | the definitions and Kueue that stay on the cluster come from the `deploy` and `main` branches, which move without this commit changing; how Argo CD applies them is part of the digest, and a way that the rehearsal does not reproduce is refused |
| be committed and as it was sealed | a record that was edited to say PASS does not count |

The rehearsal reads the Applications from the `main` branch.
What each one without a cascade finalizer deploys is applied as Argo CD's field manager, from the branch that it names.
Then the session's own clearing code runs, and the study is started by the session's own call.

What stands in for EKS:

- Argo CD is not installed, and its Applications are objects of a stand-in definition.
- The cluster has two nodes, as the scorer demands, and one of them is the control plane with its taint taken off.
- The volumes are directories under one path that both nodes mount, so a volume follows a Pod to the other node.
- The storage check of the session is replaced by one claim that is written on one node and read on the other.

A pass says that the study runs from the handover and that every cell can be a result.
It is not a result, and it says nothing about how long EBS takes.

Four records of 2026-12-29 to 2026-12-31 are kept under `results/kind-studies-eks-rehearsal`.

| Record | Code | Outcome |
|---|---|---|
| `20261229T153518Z` | this branch with the three changes below taken out | FAIL: the study ended at the definitions after 25 s, with the conflict of run 1 |
| `20261229T202926Z` | this branch, before its last three fixes | PASS: ten cells ran in 1336 s, each a result, and the four predictions held |
| `20261230T003331Z` | this branch at `7385fc2c5` | PASS: ten cells ran in 1432 s, each a result, and the four predictions held |
| `20261231T094139Z` | `dev` at `9afa2b57e` | PASS: ten cells ran, each a result, and the four predictions held; the paid run 2 started from it |

The logs of a record have this machine's paths and the cluster's addresses replaced before it is sealed.
The raw files of the cells are packed into one `cells.tar.xz` beside the verdict, and the seal covers that archive.
A cell's own seal was made before the replacement, so a record cannot be scored again from the committed files.

## Runs

| # | Date | Commit | Nodes | Outcome |
|---|---|---|---|---|
| 1 | 2026-12-29 | `d7f58e8d4` | two On-Demand `t3.large` | **no result: no cell ran** |
| 2 | 2026-12-31 | `d98898342` | two Spot `t3.large` | **PASS**: ten cells ran and the four predictions held; [the result](../../../results/2026-12-31-metered-replicas-eks/README.md) |

**Run 1 ended in the study's setup, 25 s after the study started.**
The session's log gives the start as 12:30:58 UTC and the failure as 12:31:23 UTC.
The study applies this commit's resource definitions server-side.
Argo CD had applied the `deploy` branch's definitions before, and they stay on the cluster when its Applications are cleared.
One of the six definitions differed between the two branches, so the apply ended in a conflict with Argo CD's field manager.
The session then deleted what the study had made and destroyed the cluster.
What the session cost was not measured for this document.

No kind rehearsal had met this, because each had started on an empty cluster.
Three things changed afterwards, and none of them is a prediction, a bound, a rule or the order of the cells:

| Change | Why |
|---|---|
| The study takes the definitions over with a forced apply | this commit's definitions must win, because the operator is built for them |
| The session's clearing also deletes Kueue's roles and bindings | they are in no namespace, and they would be the next conflict as soon as this commit's Kueue differs from the `main` branch's |
| A paid session needs the rehearsal above | the state that broke run 1 is now where the free run starts |

Only the definitions are forced.
Kueue, the operator and the gateway are applied without a force, so an owner that the clearing missed still stops the run.

## The studies that follow

They run in this order, and none is built yet.
Each joins only after its own kind run has a result on `dev`, with its own section here.

| Issue | What it adds to the session |
|---|---|
| #1136 | two GPU nodes, and with them a price limit, a quota check, a deadline of their own and their release on every path |
| #1132 | nothing more to buy |
| #1150 | comes last, because it takes a node away |

## Limits

- A node is closed and its Pod deleted in good order; a node that dies with the volume attached was not tried.
- No zone is lost, and no node outside the volumes' zone exists.
- The engine is a stub, so nothing here is about a real model's answers or speed.
- One replica is moved three times under one light load, so the times describe this case and are no distribution.
- Before run 2 the moves had never been rehearsed on EBS, because kind cannot move such a volume; the runner's steps for them were checked only against stand-ins.

## What changed before any run

Code reviews on 2026-12-28 and 2026-12-29 found the defects in this table.
No cell had run on EKS, so no result was known when the rules changed.

| Rule | Before | Now | Why |
|---|---|---|---|
| Prediction 3 | the count behind it looked only at the cell's own invoice | it looks at the lines of every invoice of the tenant | a request that was on a second invoice too failed its cell and still let the prediction hold |
| Prediction 1 | a cluster that could not be read at the deadline counted as a replica that did not come back | only a look that worked can say so, and without one the cell is no result | a lost connection is no evidence against the claim |
| Prediction 1 | another replica that was not ready at the deadline counted against the one that moved | only the moved replica can refute it, and another missing one leaves the cell without a result | the prediction is about the replaced replica |
| Prediction 1 | a move that ended at its limit was judged without a comparison of the clocks | the clocks are compared at its end too, and without that the cell is no result | the rule for the clocks is the same for every cell |
| Prediction 2 | a watch that had ended and was opened again still gave a time | a watch that ended before the new Pod was seen ready leaves the move without a time | the Pod may have been ready before it was seen |
| Prediction 3 | a request without a row was excused when it ended inside a gap | it is not excused when a ledger still holds its row | such a row was missed and not destroyed |
| Prediction 1 | a new Pod counted as refused by nothing when the scheduler named no lack of resources | it counts only when nothing but its volume kept it from the other node | a taint or a spread rule is not the volume failing to follow |
| Prediction 1 | the wait was counted in whole seconds of the shell and written down as 600 | it is measured on a clock that only goes forward, and the measured time is written down | a count of whole seconds can end up to a second early |
| Prediction 2 | another replica that stayed away until the deadline took the moved one's time with it | the moved one is judged by itself | the prediction is about the replaced replica |
| Prediction 2 | any end of the watch before the new Pod was ready took the time away | only one after the old Pod was last seen does | the new Pod cannot exist while the old one does |
| Prediction 3 | a request's entries were taken from its own cell's record | they are taken from the record of every cell whose files are as they were sealed | a request can be copied and billed again after its cell has ended |
| Prediction 1 | a new Pod that had been given a node counted as held back by its volume alone | it counts only while the volume is not attached to that node | a Pod whose image or probe fails has its volume and is no evidence against the claim |
| Prediction 3 | the lines and the copy of a cell counted only together | each counts when it can be read | a second bill was lost with a copy that could not be read |
| Prediction 3 | a ledger's rows counted only when their time lay in the cell's window | every row of the ledger names its request | a row with another time was billed and still counted as no bill |
| The cells of the kind run | a cell looked for a second bill only among its own rows | a second bill that a later cell shows fails it too | the prediction about the bills was refuted and the cell passed |
| Prediction 1 | a placed Pod whose volume is not attached counted as held back by it | it does not when a container of it has started | its volume was there once, so something else keeps it from being ready |
| Prediction 1 | the deadline's look and the Pod's own state were read apart | both have to be about the same Pod | a second replacement between the two reads could be taken for the first |
| Prediction 2 | the replicas were read again after the look that ended the wait | what that look saw is kept | a late move was lost when the second read failed |
| Prediction 3 | only a cell's last look at the lines and the copy counted | its first look stands in when the last could not be read | the first one can hold a second bill already |
| Prediction 3 | a ledger named only the requests of its own cell | every sealed cell's ledgers name theirs | a second entry that the copy lacks could be billed without being seen |
| Prediction 1 | a placed Pod counted as held back by its volume whatever its containers waited for | it does not when one could not pull its image or was being set up, or when it was given the closed node | its volume was there, or it was not sent to the other node |
| Predictions 1 and 2 | only the look at the deadline said whether the replica had come back | one that was ready before and is not any more leaves the cell without a result | it did come back in time, and the cell does not say why it went |
| Prediction 1 | the measured wait was the only sign of the deadline | the time of the last look is written down too and has to agree with it | one number alone could not be checked |
| The cells of the kind run | a line that no row of the cell explains was left out | in a record whose lines carry no window it still counts | that record's runner had already chosen the cell's lines |
| The cost cap | the cost was rounded to a millionth of a dollar, sometimes down | it is rounded up | a session could cost a fraction of a cent more than the cap |
| The nodes | On-Demand, and nothing said whether they stayed | On-Demand or Spot as the approval names, and a cell whose nodes changed is no result | an interruption must not be read as an answer |
| Volumes that outlive the cluster | deleted by the names of their namespaces and their time | deleted only on proof that this session owns them | another cluster of the account may use the same names |
