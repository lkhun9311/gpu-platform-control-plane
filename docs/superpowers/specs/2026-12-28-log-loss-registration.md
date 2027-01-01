# Which log lines are lost in a failure, and is anybody told: registration

Issue #1144.
Status: **the first registered run, at 3eb3029fe on kind, refuted the prediction for `flood` in all three repetitions.**
[The amendment](#amended-after-the-first-registered-run) says why and what was changed.
The second and third runs are no result.
In [the fourth](2026-12-28-lost-log-lines-design.md#the-fourth-registered-run), at f373aadf5, every prediction held, after [one correction of the scorer](#amended-after-the-fourth-registered-run) that was made once the run was seen.
A kind rehearsal with one repetition is no result.
Any change to a prediction, a bound or a rule after the first registered run is an amendment and is written as one.
Two predictions and nine rules were changed before any registered run, and [the last section](#changed-after-the-rehearsal) says why.

## The question

**Which of the gateway's log lines are lost in a failure, and can an operator tell that they are missing?**

The product part, which numbers the lines and says that some are gone, is in [the design](2026-12-28-lost-log-lines-design.md).
This run asks two things of it: how many lines each fault costs, and whether every loss is named and nothing else is.

## Setting

- One gateway replica and its collector on a node of their own; the store, the log check, Prometheus with the shipped alert rules, two stub engines and the client on another.
- Two tenants, each with its own engine and key, and no rate limit in reach.
- The kubelet's own rotation settings, 10 MiB and five files, are not changed.
- Each cell gets a new gateway Pod, so its log file is new and an alert names the cell by its Pod.
- Each cell lasts 330 s under load: 90 s before the fault, 180 s of fault, 60 s after it.
  The first two registered runs had 30 s before the fault, and so 270 s.
  Then 180 s pass, so that an alert has had its time.
  A cell without a fault lasts exactly as long.

## Which lines are expected

The log path is never asked.

1. The client writes each request's ID before it sends it, and what became of it.
2. The usage ledger of the gateway is copied once a second over HTTP, as the control API copies it.
3. A request is **proven** when the client got its whole answer or the ledger holds its row.
   A served request writes three lines: accepted, handed to a backend, finished.
4. In the `node` cell a proven request must also have ended a second before the kill, because its last line may not have been written.
5. Every other request is unsettled.
   It is counted and is no part of the lines sent.

`sent` is three times the proven requests, `lost` is what of that is not in the store, and `stored twice` is records beyond the different line numbers.

## The cells

They run in this order, three times.

| Cell | Requests a second, each tenant | Fault | Prediction |
|---|---:|---|---|
| `healthy` | 20 | none, and the gateway is replaced in good order at the end | nothing is lost, no alert, no gap in the report |
| `rotate` | 100 | none; the kubelet rotates the file at least twice under load | the same |
| `flood` | 20, and `team-b` as fast as 32 connections allow | none | `team-a` loses nothing |
| `store` | 20 | the store is gone for 180 s | nothing is lost, `GatewayLogNotChecked` fires |
| `collector` | 20 | the collector is gone for 180 s and a new one reads the files again | nothing is lost, lines are stored twice, `GatewayLogSilent` fires |
| `collector-kill` | 20 | the collector's process is killed once | at most 5 s of lines are lost |
| `rotate-stopped` | 100 | the collector is gone for 180 s while the file is rotated at least twice | lines are lost, because the collector reads the newest file and the one rotated last, and not those that are compressed |
| `node` | 20 | the node is killed and never comes back | at most 5 s of lines are lost, `GatewayLogSilent` fires |

## What refutes it

- A line is lost in `healthy`, `rotate`, `store` or `collector`, or a line of `team-a` in `flood`.
- No line is lost in `rotate-stopped`.
- `GatewayLogNotChecked` does not fire in `store`, or `GatewayLogSilent` does not in `collector`, `rotate-stopped` or `node`.
- More than 600 lines are lost in `collector-kill` or `node`, which is 5 s at this rate.
- **In any cell a line is lost and no alert about that gateway's lines fires, or the incident report on a request of that time names no gap of that gateway.**
- **In a cell without a fault and without a loss an alert fires, or the report names a gap.**
- The hole that the numbers show is smaller than the loss, or larger by more than the marks and the unsettled requests explain.
  This is not asked of `node`, whose lost lines have no number.

"Lines are stored twice" in `collector` is expected and refutes nothing.

## What is no result

A cell is no result, and never a zero, when:

- a file of its record is missing or was cut short;
- the client sent under 95% of its requests, or one was refused;
- the usage ledger lacks a row for an answered request, or over 1% of the requests have neither an answer nor a row;
- in `node`, whose ledger is lost with it, the ledger was last read over 5 s before the kill, lacks a row for a request that was answered 1 s or more before that reading, or over 1% of the requests sent before the kill have neither;
- the store holds a line of a request that the client did not send;
- the fault did not happen: the store answered or lines arrived during it, the collector did not restart, the gateway went on after its node was lost, or the file was rotated under twice while the collector was gone, or under load in `rotate`;
- the store was not asked for over 15 s after the fault, or never caught up;
- Prometheus did not read that gateway's series from the cell's first minute to the end with at most one scrape missing in a row, because an alert nobody evaluated is not a quiet one.

The study needs all 24 cells.

## Catch-up and cost

The store is asked every two seconds how many different lines of the cell it holds, and how many of them are over five seconds old.
In `flood`, which has no catch-up, it is asked for the number of lines and not of different ones.
The catch-up time runs from the moment the runner begins to take the fault away, so it includes the start of the Pod, to the first answer whose old lines are as many as those the store holds from before that same moment in the end.
Only old lines are compared with old ones, so a line that has just come cannot stand for one that is still missing.
It has the two seconds and the five in it.

The cost is the growth of the store's compressed size and index over the whole run, divided by the growth of its rows, times three million.
It covers the marks and the engines' few lines too, which are divided into the rows and not into the requests.
A price is not registered: it depends on the volume an install buys.

## How it is run

`REPS=3 bash hack/log-loss/run.sh` on kind, about three hours.
On EKS the same cells run beside another approved study, and the runner's faults need two changes there: the node is ended through its instance, and the clocks of client and nodes must be compared, which on kind are one.
That runner does not exist yet.

## Changed after the rehearsal

The first rehearsal ran every cell once with the predictions as they were first written, and it refuted two of them.
Both were changed before a registered run, so a registered run can no longer refute them as they were.

| First written | What the rehearsal showed | Now |
|---|---|---|
| The fault lasts 90 s, and `GatewayLogSilent` fires in `collector` | The alert was pending when the collector came back, and never fired. It needs about two minutes, and `GatewayLogNotChecked` in `store` fired three seconds after the fault was over. | The fault lasts 180 s. The alerts are as they were. |
| Lines are lost in `node` | No proven line was lost. The collector had sent all but the last second, and the record cannot prove the lines of that second. | At most 5 s of lines are lost, and none is no refutation. |

A review after the second rehearsal found that three rules could let a loss or a backlog pass.
They too were changed before a registered run.

| First written | What it could hide | Now |
|---|---|---|
| The catch-up ended when the store held as many lines as there were old ones | New lines could stand for old ones that had not come, so the time could be too short. The catch-up times of the first two rehearsals were taken so and are withdrawn. | Old lines are counted apart, and a record without that count is no result. |
| Any alert was an alert about a loss | `GatewayLogNotChecked` says that the store is silent, and not that a line is gone. | It does not count as one. |
| The report let a first line pass that came within 30 s of the beginning of the time it looks at, and a last one within 30 s of its end | Lines lost in those seconds were not named, and "not charged" could stand. | The report reads 30 s further on both sides, so such a hole lies between two stored numbers. |

So two things are known now and are not what the study will show:

- **A log path that is broken for under two minutes and loses nothing may raise no alert.**
- **What a lost node costs in its last second is not measured.**
  Those requests are counted as unsettled.

Later reviews found six more rules that could let something pass, and they were changed before a registered run as well.

| First written | What it could hide | Now |
|---|---|---|
| `store` and `collector` count as a fault when one question to the store within it failed, or found nothing new | The fault may have ended early, or nobody may have looked for the rest of it | The fault lasts its 180 s, and from its tenth second to its end no two observations are more than 15 s apart |
| The fault ends when Kubernetes reports the store or the collector ready again | Lines that arrive before that report counted against the fault, and the catch-up time could come out near zero | The fault ends when the runner begins to take it away |
| `node` is judged on the requests that are proven, however few they are | A ledger that was not copied, or many requests without an answer, would leave only a few proven lines to judge | `node` has the ledger and the 1% rule too, up to the ledger's last reading before the kill |
| One sample of each of the gateway's series in a cell is enough to believe that no alert fired | Prometheus may have lost the gateway before the fault, and then its silence says nothing | The series are there from the first minute to the end, or to the gateway's own end, with at most one scrape missing in a row |
| Prometheus is asked for the value every 15 s | It repeats the last sample for five minutes, so a gateway it had lost still seemed to be read | It is asked for the samples themselves with the times they were taken |
| Every rotation in the cell counts for `rotate-stopped` | The file may have been rotated only while the collector was there | Only a rotation while the collector was gone counts |

## Amended after the first registered run

The first registered run is a result and stays one: **a flood by one tenant cost the other tenant 540, 146 and 960 of its 16,200 lines.**
The other 21 cells refuted nothing.
Its table is in [the design](2026-12-28-lost-log-lines-design.md#the-first-registered-run).

**The store was killed for its memory.**
The kernel's log has a kill of the store at its limit of 512 MiB at the time of each hole: once in the first repetition, once in the second and twice in the third.
The store answers for a line before the line is on its disk, so the collector never sent the lost ones again.

**The study's own question used that memory.**
Every two seconds it asked how many different line numbers there are, which the store can count only by keeping each of them.
The shipped store was run alone at the same limit and with about as many lines, once for each question:

| Question every two seconds | Most memory | Killed | Lines lost |
|---|---:|---|---:|
| none | 91 MiB | no | 0 |
| how many lines | 119 MiB | no | 0 |
| how many different lines | 495 MiB | yes | 31,200 |
| how many different lines, and the store writes to its disk every second | 492 MiB | yes | 11,700 |

So the run does not show that a flood alone costs a line, and it does show that one reader's question can cost everybody's.

**The report was asked about the wrong request.**
In a cell without a fault it was asked about a request from the 35th second, where the other cells have their fault.
That is over 200 s before the first loss, so it had no reason to name one.
With the stored lines of the three cells in a new store, and asked about the last request before the first loss, it named each hole with its number of lines.
That is a second look at the same records and no part of the result.

| Changed | From | To |
|---|---|---|
| The study's question in `flood` | different lines | lines |
| The request that the report is asked about in a cell without a fault | the last that was answered before the 35th second | the last that was answered before the first lost one was sent; as before where none is lost |
| How often the store writes to its disk | every 5 s, its default | every second |
| Which files the collector reads | those named `.log` | the one rotated last too |
| Why lines are lost in `rotate-stopped` | only the newest file is read | the compressed ones are not read |

The last two changes are to the product.
The file that was rotated last was not needed to explain the flood; it was found while looking for the cause.
A collector that was paused over one rotation lost the 19,800 lines left in that file, and none with the change, each tried once.
A pause over two rotations still loses a file.

No prediction, bound or rule of refutation is changed.
The whole study of 24 cells has to be run again for a verdict on the changed system.

Five reviews after that, on 2026-12-29 and 30 and before the second registered run, changed twenty more things.

| First written | What it could hide | Now |
|---|---|---|
| Prometheus was asked whether it had read the gateway, and not whether it had evaluated the alerts | Alerts that nobody evaluated are as quiet as alerts with no reason to fire | The rules are evaluated for the whole cell with no more than 46 s between two evaluations that are seen, and none of them fails; anything else is no result |
| A cell without a fault whose first request lost a line had no earlier request to ask the report about | The runner stopped there, so the loss gave no result where it refutes the prediction | The report is asked about that first request |
| The report counted lines in steps that did not begin and end with the time it was asked about | A line that was lost just before that time counted as a loss within it | The steps are cut at both ends of that time |
| The number of failed evaluations was read at the end of the cell | An evaluation could fail and be counted after that reading | It is read 20 s after the end, and a sample from the end or later is needed |
| Nothing said how old the log check's last answer was | Numbers from before the end could be judged as the last ones | The check had an answer in the last 60 s |
| The store could hold more old lines than in the end | It had lost some of them, and the catch-up time says nothing then | That is no result |
| The number of missing lines and the time of the last check were read apart | A new time could stand beside an old number | Both are of one scrape |
| The check had only to be later than the catch-up | It judges nothing from its last 60 s, so it could have missed the recovered lines | Its question was asked at least 60 s later |
| Equal counts of old lines were the catch-up even if the store had started again | One line could be gone and another still on its way | A store that starts again after its first answer is no result, up to the reading of its lines |
| The catch-up was the start of the first question whose answer held all old lines | The answer can hold what came while it was on its way, and lines can still come after it | It is the end of the first answer after which no later one lacks an old line |
| The log check showed when its answer had come | A slow answer looked as if it covered the lines that came meanwhile | It shows when the question was asked |
| Nothing said whether the gauge behind GatewayLogSilent had been read | An alert without its series is as quiet as one with no reason to fire | It is read for the whole cell, as the others are |
| The check had to cover the recovery and the end of the cell | A recovery that is seen at once says nothing of the lines that came later | It must also cover the end of the last proven request, 60 s after it |
| The start of the store was compared as it is given, in whole seconds | An answer in the second of the start could be from before it | The start counts as one second later |
| The number of missing lines and the time of the check were set one after the other | A scrape in between showed an old number beside a new time | A scrape shows one answer whole |
| A gateway was looked for among the processes with a stored start, mark or end | One that lost all of these and has requests stored on both sides of the time was not named as silent | It is judged by the lines it has |
| The catch-up asked for no question near the end of the cell | A watch that stopped after its first match says nothing of the lines that came later | The last question is at most 15 s before the end |
| Nothing said whether the time of the last check had been read during the cell | GatewayLogNotChecked is quiet without it | It is read for the whole cell, as the others are |
| The first loss was looked for among the requests whose end the client saw | A request that only the ledger proves could be the lost one, and the report was asked about another time | Both the runner and the scorer take every proven request |
| A series had to be there from half a minute after the start | A Pod is found within the first minute, so a whole cell could be thrown away | One scrape may fail from the first minute on |

The third one, the one about when the check shows its answer, the one about a scrape between two numbers and the one about a gateway without a stored start, mark or end are changes to the product.
The third was checked against the shipped store with one line that was lost 3 s before the time: the report named it with the steps cut elsewhere and names nothing now.

## Amended after the second registered run

The second registered run is **no result**: 21 of its 24 cells could be judged and three could not.
In those 21 nothing was refuted, and no line was lost where none may be.

**In two `store` cells the log check had not yet named the new gateway.**
It answers every 15 s and only about lines that are a minute old.
The fault came 31 s after the start, so the check had no number of the new gateway before the store was gone.
The scorer needs one from the second minute on, and rightly refused.

**In one `rotate-stopped` cell the store was killed for its memory again.**
It was the only kill of the run, and it came while the new collector read what had piled up.
The study's question had been changed after the first run, so that was not the cause.
The same lines sent at an even pace took the store to 156 MiB at most, whatever was asked of it.

The store keeps new lines in a buffer for each core it may use, and it had no CPU limit, so it used all 32 of the machine.
The shipped store and collector were run alone on full log files, three times each ([the record](../../../results/2026-12-30-log-store-memory/README.md)):

| Lines waiting | CPU limit of the store | Most memory | Killed |
|---:|---|---:|---:|
| 80,000 | none | 454 to 494 MiB | 1 of 3 |
| 80,000 | 1 | 126 to 136 MiB | 0 of 3 |
| 320,000 | none | 500 to 509 MiB | 3 of 3 |
| 320,000 | 1 | 119 to 152 MiB | 0 of 3 |

Smaller batches from the collector and an earlier garbage collection in the store were tried first, and neither brought it below 380 MiB.

| Changed | From | To |
|---|---|---|
| The time before the fault | 30 s | 90 s |
| The CPU limit of the store | none | 1 |

The second is a change to the product.
No prediction, bound or rule of refutation is changed, and the whole study of 24 cells has to be run again.
It was, at fbb2c4417 on 2026-12-30, and [every prediction held](2026-12-28-lost-log-lines-design.md#the-third-registered-run).

## Amended after the third registered run

| First written | What it could hide | Now |
|---|---|---|
| A question that the store did not answer counted as asked at any time after the fault | A watch with one matching answer and only failed questions after it says nothing of the lines that came later | Failed questions count only until the store's first answer, and from then on two answers are at most 15 s apart, up to the end of the cell |
| A gateway with a stored start, mark or end was judged by those lines alone | One with only its start stored from long ago, and requests on both sides of the time, was not named as silent | It is judged by all the lines it has |
| A request that only the ledger proves ended when its client gave up | In a `node` cell a client that gave up after the kill took the lines of a request that had finished before it out of the count | The ledger's own time counts for it |
| The report of a cell with a fault was asked about a request from the time of the fault | A loss more than a minute from there is outside what the report covers, and the report was then refuted for not naming it | Where lines were lost it is asked about the last request that finished before the first lost one was sent, in every cell |
| The request was chosen among those whose answer the client saw | A cell without one stopped the runner before its evidence was copied | It is chosen among all proven requests, and among all sent ones where none is proven |
| The check had to cover the last end that the client saw | A gateway can finish after its client gave up, and a check from before that shows old numbers | The ledger's own time counts for a request that only it proves |
| The catch-up was rounded to a tenth of a second before it was compared | A check that was asked up to 0.05 s too early passed | It is rounded only where it is printed |
| The 15 s between two looks at the store were counted from question to question, and in a fault only from its tenth second | An answer or a failure that takes 9 s leaves up to 19 s of which nothing is known, and an answer in the first seconds of the fault was not looked at | They run from one question to the end of the next one, from the start of the fault, and from the last question to the end of the cell |
| Any gap in the report that names the Pod counted as naming the loss | It could be another gap, and the report may have been asked about another time | The gap holds the first loss; where none does and the report was not asked about that time, that is no result |
| The time of a ledger reading was its end | A page that took long shows the ledger as it was before | It is the time the page was asked for |
| The request was the last one finished before the first loss, however long before | A report covers a minute, and it looks through a week for a request without a stored line | One with a stored line that finished at most 50 s before, or else the nearest to the loss |
| A request that ended with its node could be the first loss | The scorer expects no line of it, so the report was asked about a loss that is not counted | The runner leaves out what ended less than 1 s before the kill, as the scorer does |

The second is a change to the product.
The fourth, the fifth and the last three change the runner, and the others change the scorer.
For the eighth the runner also writes down when a failed question ended; in the record of the third run it is taken to have ended when the next one began.
The third run was scored again with them: every figure and every verdict is the same.
The reports of the third run were made before the changes to the product and to the runner and were not made again.
In 6 of its 24 cells the runner would now ask about another request, sent at most 8 s before the one it asked about.

## Amended before the fourth registered run

| First written | What it could hide | Now |
|---|---|---|
| The report wrote its times to the millisecond | A gap and a request can begin or end within the same one, and the report then does not say which gap is the loss | It writes them whole, to the nanosecond, as the store has them |
| Where a cut time left that open, the stored lines that were read before the report told which gap it was | A late line can have filled the hole those lines show, and the report names the next one | Nothing but the report's own times tells, and a cut time that leaves it open is no result |
| The values of an answer about the store were read only where the cell compares them | An answer whose counts or times were lost passed for one that was read | Every answer needs counts and times that can be used, in the order they were asked, and no tenant has more old lines than lines |
| The evaluations of the alerts and their failures were matched by the time of the scrape | The failures could be those of another Prometheus | Both carry the same labels, and the instance is one of them |
| An evaluation from before the cell counted as one from its start | The process that ran it can have ended, and its count of failures with it | The first one within the cell comes at most 16 s after its start |

The first is a change to the product, and the others change the scorer.
No prediction, bound or rule of refutation is changed.
Scored again with them, the third run is no result: in the second `rotate-stopped` the report's cut times do not tell the gap of the loss from another one.
Its other 23 cells keep their figures and verdicts.
So the whole study of 24 cells has to be run again.

## Amended after the fourth registered run

The fourth run ended on 2027-01-01 and the scorer gave no result.
In the first `collector-kill` the evaluations of the alerts and their failures were "not read together".

The runner asks Prometheus for both with a range of whole seconds, and it asks for the failures at a later time that is cut to the second.
So the two answers reach back to slightly different times before the cell.
In this cell the answer with the failures held one scrape from 0.449 s before the cell began, and the other answer did not.
In the other 23 cells no scrape fell between the two times.

| First written | What it did | Now |
|---|---|---|
| The two answers had to hold the same scrapes, those from before the cell included | A scrape from before the cell, which the scorer uses for nothing, made the cell no result | The scrapes are compared from the start of the cell |

No prediction, bound or rule of refutation is changed.
A cell still has no result when one answer lacks a scrape of the other inside the cell.
The change was made after the run was seen, and the run was not repeated.
Scored again with it, the fourth run has a result in all 24 cells and no prediction is refuted.

Two more rules for the watch were added after that.

| First written | What it could hide | Now |
|---|---|---|
| The age that makes a line old was checked only after the fault, and only against one that is too short | An answer that counted by a longer age leaves out lines that had not come, and the catch-up then reads too early | Every answer counted by the registered five seconds, give or take the millisecond the client writes |
| A question could end after the next one began | The client asks one at a time, so such a record is not its own | It has no result |

Scored again with them, the fourth run is the same in every figure and verdict.
