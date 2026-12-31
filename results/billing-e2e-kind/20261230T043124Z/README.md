# GPU time to invoice, one run on kind

A Pod that held one simulated GPU for 60 s got one invoice line of 60 s at 0.000277778 USD a GPU-second, which is 0.01666668 USD.
While the meter was away for 105 s, the invoice of that window stayed open, held no GPU line, and named the span without a record.

Run by `hack/gpu-invoice-kind.sh` at commit `322bbcc21c8733d4dd4dd7d8482301cc812fb4e7`. All nine checks held (`gpu-invoice-verdict.json`, `log.txt`).

| Check | Held |
|---|---|
| the export refuses a call that carries no token | yes |
| the held window's rating Job succeeded | yes |
| the held Pod has one line of its time times the price on a final invoice | yes |
| the second run's Job ended | yes |
| a second run left every invoice and GPU row as it was | yes |
| the dropped window's rating Job failed | yes |
| the dropped window's invoice is not final | yes |
| the dropped window has no GPU line | yes |
| the reason names the span the meter did not record | yes |

`held-page.json` and `dropped-page.json` are what the meter's export answered for the two windows.
`held-line.json` and `held-invoice.json` are the rows the billing database held.

## What this run does not show

- The GPU is a simulated device of the cluster's device plugin, so no card was used.
- The two windows are given by hand. The scheduled run of a missed day needs closed UTC days and is held by the Postgres tests.
- An operator restart in the middle of a window was not tried. The ledger is on an `emptyDir` here.
- It ran once.

Addresses and the home path are taken out of `log.txt`. Everything else is as the run wrote it.
