import type { ConsoleApi } from "../api/client";
import type { TrainingJob, WaitingWorkload } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Missing, Reading, orDash, whenOr } from "../components/Reading";
import { plural } from "../components/StackRows";
import { EmptyState, KpiRow, StatusPill, answered, type Tone } from "../components/common";
import { fmtShortWhen, fmtSpan } from "../time";
import { usePoll } from "../usePoll";
import { NOT_LOOKED } from "./Queues";

export const TRAINING_POLL_MS = 30000;

const STEPS = ["In the queue", "Has its GPUs", "Running", "Done"];

// Steps shows how far a job has come; a job that failed stops where it was last seen, in red.
export function Steps({ at, bad }: { at: number; bad: boolean }) {
  return (
    <ol className={`steps${bad ? " steps-bad" : ""}`} aria-label={`Step ${at + 1} of 4: ${STEPS[at]}${bad ? ", failed" : ""}`}>
      {STEPS.map((s, i) => (
        <li key={s} aria-hidden="true" className={i < at ? "past" : i === at ? "now" : undefined}>
          {s}
        </li>
      ))}
    </ol>
  );
}

const PHASE: Record<string, { label: string; tone: Tone }> = {
  "": { label: "Not picked up yet", tone: "neutral" },
  Pending: { label: "Waiting", tone: "warn" },
  Admitted: { label: "Starting", tone: "progress" },
  Running: { label: "Running", tone: "ok" },
  Succeeded: { label: "Succeeded", tone: "ok" },
  Failed: { label: "Failed", tone: "bad" },
};
const UNKNOWN: { label: string; tone: Tone } = { label: "Unknown", tone: "warn" };

function stepOf(state: string, admittedAt: string | null, runningAt: string | null): number {
  if (["Succeeded", "SUCCEEDED"].includes(state)) return 3;
  if (["Running", "RUNNING"].includes(state) || (["Failed", "FAILED"].includes(state) && runningAt)) return 2;
  return ["Admitted", "STARTING"].includes(state) || (["Failed", "FAILED"].includes(state) && admittedAt) ? 1 : 0;
}

const TRIGGER: Record<string, string> = {
  RankFailed: "a process of it failed",
  NodeFault: "a node had a GPU fault",
  Evicted: "it lost its GPUs to other work",
  JobDeleted: "its job was deleted",
};

// waitOf finds the queue entry of a job, which belongs to a Job of the same name in the same namespace.
export const waitOf = (j: TrainingJob, waiting: WaitingWorkload[]) => waiting.find((w) => w.namespace === j.namespace && w.ownerKind === "Job" && w.ownerName === j.name);

// whyOf says where a job stands and why, from what the cluster says about it and nothing more.
export function whyOf(j: TrainingJob, waiting: WaitingWorkload[] | undefined, now: number): string {
  const last = j.attempts.at(-1);
  const ranks = j.distributed && j.readyRanks !== null ? ` ${j.readyRanks} of ${j.pods} ranks are ready.` : "";
  if (last?.state === "Stopping") return `Attempt ${last.number} is being stopped because ${TRIGGER[last.trigger ?? ""] ?? "it ended"}.${last.waitingFor ? ` It still waits for: ${last.waitingFor}` : ""}`;
  switch (j.phase) {
    case "Pending": {
      const w = waiting && waitOf(j, waiting);
      const since = `In the queue ${j.queue} for ${fmtSpan(now - Date.parse(w?.since ?? j.createdAt))}.`;
      return w ? `${since} ${w.message || w.reason ? `Kueue says: ${w.message || w.reason}` : NOT_LOOKED}` : `${since} The queue gives no reason${waiting ? " yet" : ", because it did not answer"}.`;
    }
    case "Admitted":
      return `It has its GPUs${j.admittedAt ? ` for ${fmtSpan(now - Date.parse(j.admittedAt))}` : ""}, and its Pods are starting.${ranks}`;
    case "Running":
      return `${j.admitToRunningSeconds ? `It started ${fmtSpan(Number(j.admitToRunningSeconds) * 1000)} after it got its GPUs.` : "How long it took to start was not watched."}${ranks}`;
    case "Failed":
      return last?.trigger ? `Attempt ${last.number} ended because ${TRIGGER[last.trigger] ?? last.trigger}.` : "The cluster gives no reason here.";
    case "Succeeded":
      return `Ended ${whenOr(j.phaseSince)}.`;
    default:
      return "The platform has not looked at it yet.";
  }
}

const URGENT = ["Failed", "Pending", "", "Admitted", "Running", "Succeeded"];

function counts(states: string[], cut: boolean, words: { waiting: string; running: string; failed: string }) {
  const n = (s: string) => states.filter((x) => x === s).length;
  const value = (s: string) => (cut ? "—" : String(n(s)));
  return (
    <KpiRow
      items={[
        { label: "Waiting", value: value(words.waiting), tone: n(words.waiting) > 0 ? "warn" : undefined, hint: "in a queue, without GPUs" },
        { label: "Running", value: value(words.running), hint: "with every GPU they asked for" },
        { label: "Failed", value: value(words.failed), tone: n(words.failed) > 0 ? "bad" : undefined, hint: "and not started again" },
        { label: "Jobs", value: cut ? "—" : String(states.length), hint: "that still exist in the cluster" },
      ]}
    />
  );
}

// TrainingJobs shows each training job, how far it has come and why it is not further.
export function TrainingJobs({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listTrainingJobs(signal), TRAINING_POLL_MS, "training");
  const wait = usePoll((signal) => api.listWaiting(signal), TRAINING_POLL_MS, "training-waiting");
  const list = wait.data?.data;
  // A list that could not be read is no reason, and must not read as a queue that has none.
  const waiting = !wait.error && list && answered(list.sources.workloads) ? list.workloads : undefined;
  return (
    <Reading id="training-h" title="Training jobs" headline="How far each job has come, and what holds it up." poll={poll}>
      {({ jobs, sources, truncated }, at) => (
        <>
          <Missing sources={sources} />
          {answered(sources.trainingJobs) && counts(jobs.map((j) => j.phase), truncated, { waiting: "Pending", running: "Running", failed: "Failed" })}
          {answered(sources.trainingJobs) && jobs.length === 0 && <EmptyState title="No training job">A job appears here as soon as a tenant submits one.</EmptyState>}
          {jobs.length > 0 && (
            <div className="panel">
              <DataTable
                label="Training jobs, the ones that need a look first"
                rows={[...jobs].sort((a, b) => URGENT.indexOf(a.phase) - URGENT.indexOf(b.phase) || b.createdAt.localeCompare(a.createdAt))}
                keyOf={(j) => `${j.namespace}/${j.name}`}
                columns={[
                  { name: "Job", cell: (j) => <>{j.name}<div className="sub">{j.tenant ?? `namespace ${j.namespace}`}</div><div className="sub nowrap">created {fmtShortWhen(j.createdAt)}</div></> },
                  { name: "Status", cell: (j) => <StatusPill tone={(PHASE[j.phase] ?? UNKNOWN).tone}>{(PHASE[j.phase] ?? UNKNOWN).label}</StatusPill> },
                  { name: "GPUs", num: true, cell: (j) => <>{j.gpus}<div className="sub">{j.gpuClass}</div>{j.pods > 1 && <div className="sub nowrap">{`${j.pods} × ${j.gpusPerPod}`}</div>}</> },
                  { name: "Attempts", num: true, cell: (j) => (j.maxRestarts > 0 ? `${j.attempts.length} of ${j.maxRestarts + 1}` : "—") },
                  {
                    name: "Where it is, and why",
                    cell: (j) => (
                      <>
                        <Steps at={stepOf(j.phase, j.admittedAt, j.runningAt)} bad={j.phase === "Failed"} />
                        <div className="sub wrap">{whyOf(j, waiting, at.getTime())}</div>
                      </>
                    ),
                  },
                ]}
              />
            </div>
          )}
          <Cut when={truncated} what="jobs" />
        </>
      )}
    </Reading>
  );
}

const STATE: Record<string, { label: string; tone: Tone }> = {
  WAITING: { label: "Waiting", tone: "warn" },
  STARTING: { label: "Starting", tone: "progress" },
  RUNNING: { label: "Running", tone: "ok" },
  SUCCEEDED: { label: "Succeeded", tone: "ok" },
  FAILED: { label: "Failed", tone: "bad" },
  REMOVING: { label: "Being removed", tone: "neutral" },
};

// TenantTraining shows a tenant's own jobs with what the tenant can do about each.
export function TenantTraining({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listTenantTraining(signal), TRAINING_POLL_MS, "tenant-training");
  return (
    <Reading id="training-h" title="Training jobs" headline="How far each of your jobs has come, and what you can do." poll={poll}>
      {({ items, truncated }) => (
        <>
          {counts(items.map((j) => j.state), truncated, { waiting: "WAITING", running: "RUNNING", failed: "FAILED" })}
          {items.length === 0 ? (
            <EmptyState title="No training job">A job appears here as soon as it is submitted to one of your queues.</EmptyState>
          ) : (
            <div className="panel">
              <DataTable
                label="Your training jobs, newest first"
                rows={items}
                keyOf={(j) => j.name}
                columns={[
                  { name: "Job", cell: (j) => <>{j.name}<div className="sub">in {j.queue}, created {whenOr(j.createdAt)}</div></> },
                  { name: "Status", cell: (j) => <StatusPill tone={(STATE[j.state] ?? UNKNOWN).tone}>{(STATE[j.state] ?? UNKNOWN).label}</StatusPill> },
                  { name: "GPUs", num: true, cell: (j) => <>{j.gpus}{j.pods > 1 && <div className="sub">{`${j.pods} × ${j.gpusPerPod}`}</div>}</> },
                  { name: "Attempts", num: true, cell: (j) => (j.maxRestarts > 0 ? `${j.attempts} of ${j.maxRestarts + 1}` : "—") },
                  {
                    name: "Where it is, and what you can do",
                    cell: (j) => (
                      <>
                        <Steps at={stepOf(j.state, j.admittedAt, j.runningAt)} bad={j.state === "FAILED"} />
                        {j.reason ? (
                          <div className="wrap">
                            <b>{j.reason.message}</b> <span className="sub">{j.reason.action}</span>
                          </div>
                        ) : (
                          <div className="sub">
                            {j.secondsToStart ? `Started ${fmtSpan(Number(j.secondsToStart) * 1000)} after it got its GPUs.` : "How long it took to start was not watched."}
                            {j.readyRanks !== null && ` ${orDash(j.readyRanks)} of ${plural(j.pods, "Pod")} ready.`}
                          </div>
                        )}
                      </>
                    ),
                  },
                ]}
              />
            </div>
          )}
          <Cut when={truncated} what="jobs" />
        </>
      )}
    </Reading>
  );
}
