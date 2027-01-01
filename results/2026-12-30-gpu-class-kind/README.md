# GPU classes on kind, 2026-12-30

`hack/gpu-class-kind.sh` at commit 1209707f3, with a clean tree and Kueue v0.18.3.
Two workers stood for the two kinds of cards, with two simulated cards each.
Each class had a limit of two cards for the tenant.

| Step | What was seen |
|---|---|
| A class that no flavor defines | Refused at create, and the message lists `a10g`, `l40s` and `t4` |
| A job for both `a10g` cards | Ran on the `a10g` worker |
| A second `a10g` job while both `l40s` cards were free | Not admitted for the 60s it was watched |
| A job for both `l40s` cards at that time | Ran on the `l40s` worker while the `a10g` job still waited |
| The first `a10g` job deleted | The waiting job ran on the `a10g` worker |
| A policy with one plain limit | The job named `l40s` and ran on a free `a10g` card, as before this change |

It ran once.
The cards were simulated, so this shows admission and placement and nothing about a card.
A run before this one stopped while loading an image and reached none of these steps.
Addresses and local paths were taken out of the files here.
