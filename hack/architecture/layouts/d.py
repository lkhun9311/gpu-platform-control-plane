"""D: usage and invoice integrity; ledger, rating, the invoice gate, and the accounting events kept apart."""
from engine import INK, Diagram, badge_legend, chain, legend_lines, step_legend

BADGES = {}
STEPS = ['Usage record', 'Spool to SQLite', 'Export with watermark', 'Pull and store', 'Totals over gRPC', 'Rate the window', 'Gate checks', 'Final or open']
U = 'go:internal/usage/'
API = 'text:services/control-api/src/main/'
JAVA = API + 'java/io/github/lkhun9311/gpuaas/controlapi/'
CSQL = API + 'resources/db/migration/'
BILL = 'text:services/billing/src/main/kotlin/io/github/lkhun9311/gpuaas/billing/'
BSQL = 'text:services/billing/src/main/resources/db/migration/'
JOB = BILL + 'batch/RateUsageJobConfig.kt#'
PROTO = API + 'proto/gpuaas/controlapi/v1/control_api.proto#'


def row(d, pid, owner, xs, y, items, steps=None):
    out = []
    for i, (icon, lab, src) in enumerate(items):
        st = (steps or {}).get(i)
        out.append(d.node(f'{pid}{i}', xs[i], y, icon, lab, src, owner=owner, step=st, step_at='r' if st else 'tl', inset=14 if icon == 'grpc' else 0))
    return out


def build(clean=False):
    d = Diagram('D-clean' if clean else 'D-usage-and-invoice-integrity', 'Usage and invoice integrity', None if clean else 'Metered usage to a final or open invoice', h=832 if clean else 920,
                badges=BADGES, clean=clean, terse=clean, fs=15 if clean else 13, sfs=13 if clean else 12)
    badge_legend(d)

    # ---- usage ledger: gateway to Control API
    d.group('pu', 24, 88, 1032, 288, 'Usage ledger', U + 'store.go#Store.Append', icon='ledger', stroke='#ED7100', path=True, badge='usage-ledger')
    d.group('gw', 40, 128, 480, 232, 'Gateway', 'go:internal/gateway/usage.go#UsageLedger', icon='deploy', detail='=Go · SQLite', stroke=INK, dash='6 4', rx=8, parent='pu')
    gx = [72, 184, 296, 408]
    g1 = row(d, 'g1', 'gw', gx, 168, [
        ('ledger', ['Usage record', 'outcome · tokens'], U + 'recorder.go#Recorder'), ('spool', ['Disk spool', 'optional'], U + 'spool.go#OpenSpool'),
        ('db', ['SQLite ledger', 'usage_records'], 'text:internal/usage/store.go#usage_records'), ('api', ['Export', '/usage/records'], 'text:internal/gateway/server.go#"/usage/records"')], {0: 1, 1: 2, 3: 3})
    row(d, 'g2', 'gw', gx, 272, [
        ('scissors', ['Cut short', 'outcome kept'], 'go:internal/gateway/cutshort.go#cutShortCause'), ('warning', ['ledger_losses', 'counted lost'], 'text:internal/usage/losses.go#ledger_losses'),
        ('watermark', ['Watermark', 'per page'], U + 'export.go#Store.WatermarkFloor'), ('secret', ['usage-token', 'Secret'], 'text:cmd/gateway/main.go#usage-bearer-token-file')])
    chain(d, 'ge', g1, 'usage', U + 'recorder.go#NewSpooledRecorder')
    d.group('ca', 536, 128, 504, 232, 'control-api', 'k8s:services/control-api/deploy/kind.yaml#Deployment/control-api', icon='nsl', detail='=Java · Spring', stroke=INK, dash='6 4', rx=8, parent='pu')
    cx = [568, 680, 792, 904]
    c1 = row(d, 'c1', 'ca', cx, 168, [
        ('sync', ['UsagePuller', 'scheduled'], JAVA + 'usage/UsagePuller.java#@Scheduled'), ('deploy', ['Control API', 'ingest'], JAVA + 'usage/UsageLedger.java#class UsageLedger'),
        ('postgres', ['PostgreSQL', 'usage_ledger'], CSQL + 'V1__control_api.sql#CREATE TABLE usage_ledger'), ('grpc', ['UsageService', '=gRPC · TLS'], [PROTO + 'service UsageService', API + 'kotlin/io/github/lkhun9311/gpuaas/controlapi/grpc/GrpcTransport.kt#TLS'])], {1: 4})
    row(d, 'c2', 'ca', cx, 272, [
        ('watermark', ['ingest_cursors', 'per source'], CSQL + 'V1__control_api.sql#CREATE TABLE ingest_cursors'), ('warning', ['ingest_gaps', 'open spans'], CSQL + 'V5__ingest_gaps.sql#CREATE TABLE ingest_gaps'),
        ('db', ['usage_conflicts', 'kept copies'], CSQL + 'V1__control_api.sql#CREATE TABLE usage_conflicts'), ('key', ['Signed token', 'bound caller'], JAVA + 'security/TokenCallers.java#class TokenCallers')])
    d.edge('pull', [d.R(g1[3]), d.L(c1[0])], 'usage', g1[3]['id'], c1[0]['id'], JAVA + 'usage/GatewayUsageClient.java#/usage/records')
    chain(d, 'ce', c1, 'usage', JAVA + 'usage/UsagePuller.java#class UsagePuller')

    # ---- rating
    d.group('pr', 1072, 88, 504, 288, 'Rating', 'text:services/billing/README.md#rateUsageJob', icon='kotlin', stroke='#ED7100')
    d.group('bl', 1088, 128, 472, 232, 'billing', 'k8s:services/control-api/deploy/billing-kind.yaml#CronJob/billing-rate', icon='nsl', detail='=Kotlin · Spring Batch', stroke=INK, dash='6 4', rx=8, parent='pr')
    bx = [1120, 1232, 1344, 1456]
    b1 = row(d, 'b1', 'bl', bx, 168, [
        ('kotlin', ['rateUsageJob', 'per window'], JOB + '"rateUsageJob"'), ('postgres', ['PostgreSQL', 'invoice lines'], BSQL + 'V1__billing.sql#CREATE TABLE invoice_lines'),
        ('invoice', ['Invoice', 'per tenant'], BSQL + 'V1__billing.sql#CREATE TABLE invoices'), ('money', ['Payable', 'USD then KRW'], JOB + 'Money.payable(exact)')], {0: 5, 2: 6})
    row(d, 'b2', 'bl', bx, 272, [
        ('tag', ['token_prices', 'versioned'], BSQL + 'V1__billing.sql#CREATE TABLE token_prices'), ('money', ['fx_rates', 'dated'], BSQL + 'V1__billing.sql#CREATE TABLE fx_rates'),
        ('cronjob', ['billing-rate', 'CronJob'], 'k8s:services/control-api/deploy/billing-kind.yaml#CronJob/billing-rate'), ('api', ['Invoice API', '=REST'], BILL + 'web/InvoiceController.kt#@GetMapping("/invoices/{tenant}")')])
    d.edge('grpc', [d.R(c1[3]), d.L(b1[0])], 'usage', c1[3]['id'], b1[0]['id'], BILL + 'controlapi/ControlApiUsage.kt#class ControlApiUsage')
    chain(d, 'be', b1, 'usage', JOB + 'invoiceLineWriter')

    # ---- the gate
    d.group('pg', 24, 392, 1552, 264, 'Invoice gate', JOB + 'fun reconcileInvoice', icon='invoice', detail='checks in order', stroke='#D13212', path=True, badge='invoice-gate')
    xs = [56 + 192 * i for i in range(8)]
    k = row(d, 'k', 'pg', xs, 432, [
        ('invoice', ['Invoice', 'window closed'], JOB + 'fun openInvoice'), ('timer', ['Caught up', 'ingested through'], JOB + 'answer.ingestedThrough'),
        ('calc', ['Counts', '+resolved', 'engine counts'], JOB + 'linesNeedingAnEngineCount'), ('reconcile', ['Billed', 'equals metered'], JOB + 'reconcile(billed, metered)'),
        ('money', ['FX rate', 'fresh'], JOB + 'maxRateAge'), ('checklist', ['FINAL', 'reconciled'], JOB + 'store.finalize'),
        ('api', ['Invoice API', 'final or open'], BILL + 'web/InvoiceController.kt#@GetMapping("/invoices/{tenant}")'), ('client', ['Tenant', 'invoice'], BILL + 'web/InvoiceController.kt#fun invoice')], {0: 7, 5: 8})
    chain(d, 'ke', k, 'usage', JOB + 'fun reconcileInvoice')
    outs = [(['OPEN', '=ledger behind'], 'LedgerIncompleteException'), (['OPEN', '=INCOMPLETE'], 'UncountedUsageException'), (['MISMATCH', '=run failed'], 'InvoiceMismatchException'), (['RECONCILED', '=not final'], 'NoFxRateException')]
    for i, (lab, name) in enumerate(outs):
        x = xs[i + 1]
        o = d.node(f'o{i}', x, 560, 'warning', lab, JOB + name, owner='pg')
        d.edge(f'oe{i}', [d.R(k[i + 1], 16), (x + 80, 472), (x + 80, 584), d.R(o)], 'block', k[i + 1]['id'], o['id'], JOB + name)
    d.node('rerun', xs[5], 560, 'refresh', ['Relaunch', 'same window'], JOB + '.allowStartIfComplete(true)', owner='pg')
    d.node('audit', xs[6], 560, 'db', ['Reconciliation', 'recorded'], BSQL + 'V1__billing.sql#CREATE TABLE invoice_reconciliations', owner='pg')
    d.node('kept', xs[7], 560, 'lock', ['Final invoice', 'immutable'], BSQL + 'V1__billing.sql#CREATE TRIGGER', owner='pg')

    # ---- three accounting events, and the planned trace link
    cut = 'go:internal/gateway/cutshort.go#cutShortCause'
    lost = 'text:internal/usage/losses.go#ledger_losses'
    gap = CSQL + 'V5__ingest_gaps.sql#CREATE TABLE ingest_gaps'
    plan = 'manual: no code joins an invoice line to a trace yet'
    lanes = [('lc', 'Cut short', 'scissors', 'cut-short', [('vllm', ['Engine stops', 'mid-stream'], cut), ('scissors', ['Cut short', 'outcome'], cut), ('ledger', ['Record kept', 'engine count'], 'go:internal/gateway/usage.go#recordOutcome')]),
             ('ll', 'Lost record', 'warning', 'lost-record', [('power', ['Process killed', 'records lost'], lost), ('warning', ['ledger_losses', 'span'], lost), ('watermark', ['Ingest gap', 'opened'], gap)]),
             ('lg', 'Ingest gap', 'watermark', 'ingest-gap', [('db', ['Ledger', '+replaced', 'new file'], 'text:services/control-api/README.md#A new `ledgerId`'), ('warning', ['ingest_gaps', 'from · to'], gap), ('invoice', ['Invoice', 'stays open'], JOB + 'LedgerIncompleteException')]),
             ('lt', 'Trace link', 'link', 'billing-trace', [('invoice', ['Invoice line', 'per request'], BSQL + 'V1__billing.sql#CREATE TABLE invoice_lines'), ('link', ['Trace id', 'in the ledger'], 'path:services/control-api/src/main/resources/db/migration/V4__usage_trace_id.sql'), ('jaeger', ['Request trace', 'Jaeger'], 'k8s:config/tracing-kind/jaeger.yaml#Deployment/jaeger')])]
    for j, (lid, title, icon, claim, items) in enumerate(lanes):
        x0 = 24 + 392 * j
        planned = claim == 'billing-trace'
        d.group(lid, x0, 672, 376, 144, title, ['path:' + e for e in BADGES[claim]['evidence']], icon=icon, stroke='#7D8998' if planned else '#D13212', dash='6 4' if planned else None, path=True, badge=claim)
        ns = [d.node(f'{lid}{i}', x0 + 32 + 120 * i, 712, ic, lab, src, owner=lid) for i, (ic, lab, src) in enumerate(items)]
        chain(d, lid + 'e', ns, 'opt' if planned else 'block', plan if planned else items[1][2])

    step_legend(d, 24, 856, STEPS, cols=4, colw=264)
    legend_lines(d, 1104, 852, [('usage', None, 'usage and billing data'), ('block', None, 'fault · refusal'), ('opt', '6 4', 'designed only')], cols=2, colw=232)
    return d
