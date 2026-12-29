import type { ConsoleApi } from "../api/client";
import type { RecoveryTest } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Missing, Reading, whenOr } from "../components/Reading";
import { EmptyState, KpiRow, StatusPill, answered, type Tone } from "../components/common";
import { usePoll } from "../usePoll";

const RECOVERY_POLL_MS = 30000;

const SCENARIO: Record<string, string> = { ServingPodKilled: "A model server copy is killed", DegradedNode: "A node's GPU goes bad" };

// resultOf never calls a test passed that did not see its target break, because the target may never have been touched.
export function resultOf(t: RecoveryTest): { label: string; tone: Tone; text: string } {
  if (t.phase === "Refused") return { label: "No result", tone: "warn", text: t.reason ?? "The test could not be judged." };
  if (t.phase !== "Complete") return { label: t.phase === "Observing" ? "Watching" : "Not started", tone: "progress", text: `It watches for ${t.windowSeconds} seconds.` };
  if (t.verdict === "Recovered" && t.recoveredAtSeconds !== null)
    return {
      label: t.relapsedAtSeconds === null ? "Recovered" : "Recovered, then broke again",
      tone: t.relapsedAtSeconds === null ? "ok" : "warn",
      text: `Healthy again ${t.recoveredAtSeconds} seconds after the start, and ${t.recoversWithinSeconds} were allowed.${t.relapsedAtSeconds === null ? "" : ` It broke again at ${t.relapsedAtSeconds} seconds.`}`,
    };
  if (t.verdict === "NotRecovered")
    return { label: "Did not recover", tone: "bad", text: t.recoveredAtSeconds === null ? `Not healthy within the ${t.recoversWithinSeconds} seconds allowed.` : `Healthy again after ${t.recoveredAtSeconds} seconds, but only ${t.recoversWithinSeconds} were allowed.` };
  return { label: "No result", tone: "warn", text: t.reason ?? "The test ended without a verdict." };
}

// RecoveryTests shows the faults that were caused on purpose and whether the platform came back in time.
export function RecoveryTests({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listRecoveryTests(signal), RECOVERY_POLL_MS, "recovery");
  return (
    <Reading id="recovery-h" title="Recovery tests" headline="Faults caused on purpose, and whether the platform came back in time." poll={poll}>
      {({ tests, sources, truncated }) => {
        const n = (label: string) => tests.filter((t) => resultOf(t).label.startsWith(label)).length;
        const value = (x: number) => (truncated ? "—" : String(x));
        return (
          <>
            <Missing sources={sources} />
            {answered(sources.recoveryTests) && (
              <KpiRow
                items={[
                  { label: "Recovered", value: value(n("Recovered")), unit: truncated ? undefined : `of ${tests.length}`, hint: "within the time allowed" },
                  { label: "Did not recover", value: value(n("Did not")), tone: n("Did not") > 0 ? "bad" : undefined, hint: "in the time allowed" },
                  { label: "No result", value: value(n("No result")), tone: n("No result") > 0 ? "warn" : undefined, hint: "not counted as passed" },
                ]}
              />
            )}
            {answered(sources.recoveryTests) && tests.length === 0 && <EmptyState title="No recovery test">A test appears here when an operator starts one.</EmptyState>}
            {tests.length > 0 && (
              <div className="panel">
                <DataTable
                  label="Recovery tests, newest first"
                  rows={[...tests].sort((a, b) => b.createdAt.localeCompare(a.createdAt))}
                  keyOf={(t) => `${t.namespace}/${t.name}`}
                  columns={[
                    { name: "Test", cell: (t) => <>{SCENARIO[t.scenario] ?? t.scenario}<div className="sub">{t.name}</div></> },
                    { name: "Target", cell: (t) => <span className="wrap">{t.targetNamespace && <span className="ns">{t.targetNamespace} / </span>}{t.targetName}</span> },
                    { name: "Result", cell: (t) => <><StatusPill tone={resultOf(t).tone}>{resultOf(t).label}</StatusPill><div className="sub wrap">{resultOf(t).text}</div></> },
                    { name: "Target broke", cell: (t) => (t.observedUnhealthy ? "Seen" : "Not seen") },
                    { name: "Started", nowrap: true, cell: (t) => whenOr(t.startedAt) },
                  ]}
                />
              </div>
            )}
            <Cut when={truncated} what="tests" />
          </>
        );
      }}
    </Reading>
  );
}
