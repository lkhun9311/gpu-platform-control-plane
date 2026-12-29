import type { ConsoleApi } from "../api/client";
import type { GpuNode, NodeList } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Missing, Reading, orDash, sumAll, whenOr, restOf } from "../components/Reading";
import { plural } from "../components/StackRows";
import { colourOf } from "../components/ShareBar";
import { EmptyState, KpiRow, StatusPill, answered, useViewToggle, type Tone } from "../components/common";
import { usePoll } from "../usePoll";

export const NODES_POLL_MS = 30000;

export const NO_TENANT = "No tenant known";

// isFaulty is a node that the platform took out of use for a fault, or that does not answer the cluster.
export const isFaulty = (n: GpuNode): boolean => n.health?.phase === "Quarantine" || n.ready === false;

// Without the health records a node with a bad GPU looks like any other, so watched says whether they were read.
export function nodeState(n: GpuNode, watched: boolean): { label: string; tone: Tone } {
  if (n.health?.phase === "Quarantine") return { label: "Out of use, GPU fault", tone: "bad" };
  if (n.ready === false) return { label: "Not ready", tone: "bad" };
  if (n.ready === null) return { label: "State not known", tone: "warn" };
  if (!n.schedulable) return { label: "Closed to new work", tone: "warn" };
  if (n.health?.phase === "Pending") return { label: "Being checked", tone: "progress" };
  return watched ? { label: "Ready", tone: "ok" } : { label: "Ready, faults not known", tone: "warn" };
}

interface Cell {
  kind: string;
  name: string;
}

// cellsOf gives one cell to each GPU of a node; who holds which card is not known, so the cells are only counted per tenant.
export function cellsOf(n: GpuNode, colour: (tenant: string) => string, watched: boolean): Cell[] {
  const all = n.gpus ?? 0;
  if (n.gpusHeld === null) return Array.from({ length: all }, () => ({ kind: "unknown", name: "use not known" }));
  const held = n.holders.flatMap((h) => Array.from({ length: h.gpus }, () => (h.tenant === null ? { kind: "whole", name: NO_TENANT } : { kind: colour(h.tenant), name: h.tenant })));
  const free = Math.max((n.gpusAllocatable ?? all) - held.length, 0);
  // A free card on a node that takes no new work is not to be had, and must not be counted as room.
  const open = nodeState(n, watched).tone === "ok";
  // The same node would be open if its health were known to be good, so nobody can say what its free cards are.
  // A node that did not say how many cards it offers has not said that the cards nobody holds are to be had.
  const spare = n.gpusAllocatable === null ? { kind: "unknown", name: "not held, offer not known" } : open ? { kind: "free", name: "free" } : nodeState(n, true).tone === "ok" ? { kind: "unknown", name: "not held, faults not known" } : { kind: "off", name: "not offered" };
  const cells = [...held, ...Array.from({ length: free }, () => spare)];
  return [...cells, ...Array.from({ length: Math.max(all - cells.length, 0) }, () => ({ kind: "off", name: "not offered" }))];
}

function countOf(cells: Cell[]): string {
  const counts = new Map<string, number>();
  for (const c of cells) counts.set(c.name, (counts.get(c.name) ?? 0) + 1);
  return [...counts].map(([name, n]) => `${name} ${n}`).join(", ");
}

const signalOf = (n: GpuNode) => [n.health?.signalSource, n.health?.signalCode].filter(Boolean).join(" ");

function NodeCard({ n, colour, watched }: { n: GpuNode; colour: (tenant: string) => string; watched: boolean }) {
  const { label, tone } = nodeState(n, watched);
  const cells = cellsOf(n, colour, watched);
  return (
    <li className={`panel node${isFaulty(n) ? " node-bad" : ""}`}>
      <div className="node-head">
        <h3 className="wrap">{n.name}</h3>
        <StatusPill tone={tone}>{label}</StatusPill>
      </div>
      <p className="meta">{[n.gpuClass ?? n.gpuProduct, n.machineType].filter(Boolean).join(", ") || "GPU class not known"}</p>
      {n.gpus === null ? (
        <p className="gpu-count">How many GPUs it has is not known.</p>
      ) : (
        <>
          <div className="gpu-cells" aria-hidden="true">
            {cells.map((c, i) => (
              <i key={i} className={`gpu ${c.kind}`} title={c.name} />
            ))}
          </div>
          <p className="gpu-count">
            <b>{n.gpusHeld === null ? "—" : n.gpusHeld}</b> of {plural(n.gpus, "GPU")} in use
          </p>
          <p className="sub">{countOf(cells)}</p>
        </>
      )}
      {isFaulty(n) && n.health && (
        <p className="sub">
          {signalOf(n) || "No signal named"}, since {whenOr(n.health.since, "a time that is not known")}
        </p>
      )}
    </li>
  );
}

function Nodes({ data }: { data: NodeList }) {
  const [asTable, toggle] = useViewToggle("Grid");
  const { nodes, sources, truncated } = data;
  if (!answered(sources.nodes)) return <Missing sources={sources} />;
  const names = nodes.flatMap((n) => n.holders.flatMap((h) => (h.tenant === null ? [] : [h.tenant])));
  const colour = colourOf(names);
  const all = sumAll(nodes, (n) => n.gpus, truncated);
  const held = sumAll(nodes, (n) => n.gpusHeld, truncated);
  const faulty = nodes.filter(isFaulty);
  // Without the health records a count would call a node with a bad GPU sound.
  const watched = answered(sources.nodeHealth);
  const free = sumAll(nodes.filter((n) => nodeState(n, true).tone === "ok"), (n) => (n.gpusAllocatable === null || n.gpusHeld === null ? null : Math.max(n.gpusAllocatable - n.gpusHeld, 0)), truncated || !watched);
  const legend = [...[...new Set(names)].sort().map((t) => [colour(t), t]), ...(nodes.some((n) => n.holders.some((h) => h.tenant === null)) ? [["whole", NO_TENANT]] : []), ["free", "Free"], ...(nodes.some((n) => cellsOf(n, colour, watched).some((c) => c.kind === "off")) ? [["off", "Not offered to work"]] : [])];
  return (
    <>
      <Missing sources={sources} />
      <KpiRow
        items={[
          { label: "GPUs in use", value: orDash(held), unit: all === null ? undefined : `of ${all}`, hint: held === null ? "not known for every node, so there is no total" : "held by a workload, busy or not" },
          { label: "Free on ready nodes", value: orDash(free), hint: watched ? "can be given to work now" : "not known without the faults" },
          { label: "Nodes", value: truncated ? "—" : String(nodes.length), hint: "that have GPUs" },
          watched
            ? { label: "Nodes with a fault", value: truncated ? "—" : String(faulty.length), tone: faulty.length > 0 ? "bad" : undefined, hint: faulty.length > 0 ? "no new work goes there" : restOf(truncated, "none is out of use") }
            : { label: "Nodes with a fault", value: "—", tone: "warn", hint: "nobody can say now" },
        ]}
      />
      {nodes.length === 0 ? (
        <EmptyState title="No GPU node">No node in the cluster has a GPU now. A node appears here as soon as it joins.</EmptyState>
      ) : (
        <>
          <div className="bar-head">
            <ul className="legend" aria-label="Colours">
              {legend.map(([kind, name]) => (
                <li key={name}>
                  <i className={`gpu small ${kind}`} aria-hidden="true" />
                  {name}
                </li>
              ))}
            </ul>
            {toggle}
          </div>
          {asTable ? (
            <div className="panel">
              <DataTable
                label="GPU nodes"
                rows={nodes}
                keyOf={(n) => n.name}
                columns={[
                  { name: "Node", cell: (n) => n.name },
                  { name: "State", cell: (n) => <StatusPill tone={nodeState(n, watched).tone}>{nodeState(n, watched).label}</StatusPill> },
                  { name: "GPU class", cell: (n) => n.gpuClass ?? n.gpuProduct ?? "—" },
                  { name: "Machine", cell: (n) => n.machineType ?? "—" },
                  { name: "In use", num: true, cell: (n) => `${orDash(n.gpusHeld)} of ${orDash(n.gpus)}` },
                  { name: "Held by", cell: (n) => (n.holders.length === 0 ? "—" : n.holders.map((h) => <div key={`${h.namespace}/${h.pod}`} className="wrap">{h.tenant ?? NO_TENANT}: {h.pod}, {plural(h.gpus, "GPU")}</div>)) },
                  { name: "Fault signal", cell: (n) => (n.health?.phase === "Quarantine" ? `${signalOf(n) || "—"}, ${whenOr(n.health.since)}` : "—") },
                ]}
              />
            </div>
          ) : (
            <ul className="node-grid" aria-label="GPU nodes">
              {[...nodes].sort((a, b) => Number(isFaulty(b)) - Number(isFaulty(a)) || a.name.localeCompare(b.name)).map((n) => (
                <NodeCard key={n.name} n={n} colour={colour} watched={watched} />
              ))}
            </ul>
          )}
        </>
      )}
      <Cut when={truncated} what="nodes" />
    </>
  );
}

// GpuNodes shows the GPUs of each node, how many each tenant holds, and the nodes that are out of use.
export function GpuNodes({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listNodes(signal), NODES_POLL_MS, "nodes");
  return (
    <Reading id="nodes-h" title="GPU nodes" headline="The GPUs of each node and how many of them each tenant holds." poll={poll}>
      {(data) => <Nodes data={data} />}
    </Reading>
  );
}
