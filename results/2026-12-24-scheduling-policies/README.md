# What quota, weighted sharing and rack placement each give up

**Answer: with one node required, Kueue v0.18.3 left a loan of single-card jobs in place until the jobs ended, although evicting four of them would have served its owner.**
The owner of the quota waited 65 seconds and nothing was evicted, in both runs and with fair sharing on or off.
Five of the eight registered predictions held in both runs, and three were refuted.

- Registration: [the design, frozen before the runs](../../docs/superpowers/specs/2026-12-24-scheduling-policies-design.md)
- Records: [run 1](../../hack/sched-policy/runs/20261224-run1), [run 2](../../hack/sched-policy/runs/20261224-run2)
- Setting: one kind cluster, the real kube-scheduler, Kueue v0.18.3 and 16 **simulated** cards on four nodes.
Nothing here is about real cards, bandwidth or training speed.

## The loan that was not given back

Tenant x borrows y's four cards of type a, so it holds all eight of that type on two nodes.
After 30 seconds y asks for four cards on one node, which is inside its own quota.

| The loan | Policy | y admitted after | y running after | Work of x lost |
|---|---|---|---|---|
| Eight one-card jobs | quota only, or with fair sharing | 0.1 s | 62.8 to 63.2 s | 122 to 125 card-seconds |
| Eight one-card jobs | rack placement, or both | 65.1 to 65.8 s | 67.2 to 67.8 s | none |
| One job of two pods with four cards each | all four | not judged | 2.8 to 3.6 s | 238 to 251 card-seconds |

- **Without rack placement** Kueue evicted four jobs at once, but the four cards were on both nodes, so y's pod still had no node.
The evicted work bought nothing.
- **With rack placement** Kueue evicted nobody and said "couldn't assign flavors to pod set main: flavor b doesn't match node affinity, insufficient unused quota for nvidia.com/gpu in flavor a, 4 more needed".
Its log said that there were no candidate workloads allowed for preemption.
- **With one large job as the loan** y ran within 4 seconds, but x lost all eight cards' work although only four were borrowed.

### Why

Kueue takes candidates off one by one in a fixed order and tries the placement after each.
A tenant may be reclaimed from only down to its own quota, which is four cards here.
When the first four candidates are on both nodes, the search stops at that limit with two free cards on each node, and it does not try the four that share a node.

This is not an unlucky order.
Of candidates with one priority the most recently admitted goes first, by a time kept in whole seconds, and ties are broken by the Workload's random UID.
The eight jobs were admitted within one or two seconds, four per node, and in all four recordings the first four candidates were on both nodes.
With all eight tied, only 2 of the 70 possible sets of four are the jobs of one node.

A unit test against Kueue main of 2026-12-23 (e79c27d20) gives the same split: with the first four candidates on one node all four are chosen, and with candidates alternating between the nodes none is.
The upstream pull request [kubernetes-sigs/kueue#17834](https://github.com/kubernetes-sigs/kueue/pull/17834) describes the same cause and changes the search without fair sharing.
It was open and not merged on 2026-12-24.

## All predictions

| # | What was predicted | Run 1 | Run 2 |
|---|---|---|---|
| 1 | A pair that needs one rack waits for it, and a small job runs meanwhile | held | held |
| 2 | The message that names the rack is replaced at once by one that does not help | held, after 8 to 9 ms | held, after 9 to 10 ms |
| 3 | Without fair sharing two equal tenants split the borrowed cards evenly | held | **refuted**: x had 0.577 under `quota` |
| 4 | The same with an idle loan in place | **refuted**: x had 0.625 under `topology` | held |
| 5 | A four-card job inside its quota is overtaken for over 80 s, and strict order prevents it | held | held |
| 6 | Without rack placement a job is charged for cards no node can give it | held | held |
| 7 | One large job on loan is lost whole | held | held |
| 8 | With rack placement the owner of the quota is served within 8 s | **refuted**: 67.5 s | **refuted**: 67.2 and 67.8 s |

- **3 and 4:** without fair sharing x got 0.500 to 0.625 of the cards, depending on the order in which jobs of one moment were taken.
With fair sharing it got 0.377 to 0.380 and 0.253 to 0.258, so the weights took the chance out of it.
- **5:** 17 later jobs passed the four-card job, which waited 94.7 to 111.4 s.
One node would have been free after 12.0 to 17.1 s had nothing been admitted behind it.
Under strict order it waited 8.7 to 25.5 s.

The order of admissions repeated where jobs came one at a time, except for 2 to 4 places in five of the overtaking segments.
In the two segments where 72 jobs came at one moment, 61 to 70 places differed between the runs.

The first run had one segment disturbed by a slow host, `overtake-four` under `fair`, which was replayed once; the disturbed recording is kept beside it.

## What an operator can take from this

- Lend cards to jobs that can be ended in groups that fill a node, or give the lender's workload a node of its own; a loan of small jobs may not come back when it is asked for.
- Use fair sharing when a share has to be predictable.
- Use strict order when a large job must not be passed, and accept that cards stay idle while it waits.

## Limits

- Simulated cards, two tenants, one priority and jobs of seconds.
- Two runs of each segment, so this shows that the behaviour happens and not how often it would in a fleet.
- The controller's own log is not in the records because of its size; the sentence quoted from it stood in both runs for this job, under both policies with rack placement.

## Reproduce

```sh
OUT=ex/sched-policy hack/sched-policy/run.sh
python3 hack/sched-policy/score.py hack/sched-policy/runs/20261224-run1 hack/sched-policy/runs/20261224-run2
```
