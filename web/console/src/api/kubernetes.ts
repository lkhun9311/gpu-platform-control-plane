import { getJson, type Fetch } from "./client";
import type { Condition, Deployment } from "./types";

// The subset of api/v1/inferencedeployment_types.go the console reads.
interface RawInferenceDeployment {
  metadata: { namespace?: string; name?: string; generation?: number };
  spec?: {
    model?: { name?: string };
    replicas?: number;
    replicasOwner?: string;
    autoscaling?: object;
    engine?: { vllm?: { profile?: string } };
    routing?: { policy?: string };
  };
  status?: {
    phase?: string;
    observedGeneration?: number;
    readyReplicas?: number;
    lastTransitionTime?: string;
    conditions?: Condition[];
  };
}

export const INFERENCE_DEPLOYMENTS_PATH = "/apis/platform.lkhun9311.github.io/v1/inferencedeployments";

export function toDeployment(raw: RawInferenceDeployment): Deployment {
  const status = raw.status ?? {};
  return {
    namespace: raw.metadata.namespace ?? "",
    name: raw.metadata.name ?? "",
    model: raw.spec?.model?.name ?? "",
    generation: raw.metadata.generation ?? 0,
    // A missing observedGeneration means the controller has never written status, which is 0 and not "caught up".
    observedGeneration: status.observedGeneration ?? 0,
    // Under an External owner or spec.autoscaling, spec.replicas is only the starting count, so showing it as the target would misstate the rollout.
    // The controller judges both against the rendered Deployment's own count (replicaTarget in internal/controller/inferencedeployment_controller.go).
    desiredReplicas:
      raw.spec?.replicasOwner === "External" || raw.spec?.autoscaling != null ? null : (raw.spec?.replicas ?? 0),
    readyReplicas: status.readyReplicas ?? 0,
    engineProfile: raw.spec?.engine?.vllm?.profile ?? null,
    routingPolicy: raw.spec?.routing?.policy ?? null,
    phase: status.phase ?? "",
    // The reconciler never writes status.lastTransitionTime, while meta.SetStatusCondition stamps the Available condition on every status change.
    lastTransitionTime:
      status.conditions?.find((c) => c.type === "Available")?.lastTransitionTime ?? status.lastTransitionTime ?? null,
    conditions: status.conditions ?? [],
  };
}

export async function listInferenceDeployments(
  fetchFn: Fetch,
  base: string,
  signal?: AbortSignal,
): Promise<Deployment[]> {
  const list = await getJson<{ items: RawInferenceDeployment[] }>(fetchFn, `${base}${INFERENCE_DEPLOYMENTS_PATH}`, {
    signal,
  });
  return list.items
    .map(toDeployment)
    .sort((a, b) => a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name));
}
