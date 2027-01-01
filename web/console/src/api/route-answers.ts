import type { ComputeApi, DeploymentAnswer, InvoiceAnswer, InvoiceList, KeyList, KeySnapshot, NodeList, QueueList, QuotaList, RecoveryList, Tenant, TenantQuota, TrainingList, WaitingList } from "./compute-types";

// These are answers of the console's server as it gave them, with a real API server, control API and billing service behind it and made-up tenants in them.
// Each one has to satisfy the type the pages are written against, so a page that expects another shape does not compile.
// They are for the tests only, and no page imports them.

type Answer<K extends keyof ComputeApi> = Awaited<ReturnType<ComputeApi[K]>>["data"];

export const NODES = {
  sources: {
    nodeHealth: {
      state: "answered"
    },
    nodes: {
      state: "answered"
    },
    pods: {
      state: "answered"
    },
    quotaPolicies: {
      state: "answered"
    }
  },
  truncated: false,
  nodes: [
    {
      name: "gpu-node-1",
      ready: true,
      schedulable: true,
      gpuClass: "a10g",
      gpuProduct: "NVIDIA-A10G",
      machineType: "g5.12xlarge",
      gpus: 4,
      gpusAllocatable: 4,
      gpusHeld: 4,
      health: {
        phase: "Ready",
        since: "2026-12-28T12:05:19Z"
      },
      holders: [
        {
          tenant: "team-a",
          namespace: "serve-a",
          pod: "chat-0",
          gpus: 2
        },
        {
          tenant: "team-a",
          namespace: "serve-a",
          pod: "chat-1",
          gpus: 1
        },
        {
          tenant: "team-b",
          namespace: "train-b",
          pod: "eval-0",
          gpus: 1
        }
      ]
    },
    {
      name: "gpu-node-2",
      ready: true,
      schedulable: true,
      gpuClass: "a10g",
      gpuProduct: "NVIDIA-A10G",
      machineType: "g5.12xlarge",
      gpus: 4,
      gpusAllocatable: 4,
      gpusHeld: 4,
      health: {
        phase: "Ready",
        since: "2026-12-28T12:05:19Z"
      },
      holders: [
        {
          tenant: "team-b",
          namespace: "train-b",
          pod: "ddp-0",
          gpus: 4
        }
      ]
    },
    {
      name: "gpu-node-3",
      ready: true,
      schedulable: true,
      gpuClass: "a10g",
      gpuProduct: "NVIDIA-A10G",
      machineType: "g5.12xlarge",
      gpus: 4,
      gpusAllocatable: 4,
      gpusHeld: 4,
      health: {
        phase: "Ready",
        since: "2026-12-28T12:05:19Z"
      },
      holders: [
        {
          tenant: "team-b",
          namespace: "train-b",
          pod: "ddp-1",
          gpus: 4
        }
      ]
    },
    {
      name: "gpu-node-4",
      ready: true,
      schedulable: false,
      gpuClass: "a10g",
      gpuProduct: "NVIDIA-A10G",
      machineType: "g5.12xlarge",
      gpus: 4,
      gpusAllocatable: 4,
      gpusHeld: 0,
      health: {
        phase: "Quarantine",
        signalSource: "dcgm",
        signalCode: "XID 79",
        since: "2026-12-28T12:05:19Z"
      },
      holders: []
    },
    {
      name: "gpu-node-5",
      ready: null,
      schedulable: true,
      gpuProduct: "NVIDIA-A10G",
      machineType: "g5.2xlarge",
      gpus: 1,
      gpusAllocatable: 1,
      gpusHeld: 1,
      health: null,
      holders: [
        {
          tenant: null,
          namespace: "gpu-platform-control-plane-system",
          pod: "stray",
          gpus: 1
        }
      ]
    }
  ]
} satisfies NodeList;

export const QUEUES = {
  sources: {
    clusterQueues: {
      state: "answered"
    },
    localQueues: {
      state: "answered"
    },
    quotaPolicies: {
      state: "answered"
    }
  },
  truncated: false,
  clusterQueues: [
    {
      name: "gpu-shared",
      tenant: null,
      cohort: "gpu-platform",
      active: true,
      gpuQuota: 4,
      gpusUsed: 1,
      gpusBorrowed: 0,
      waiting: 1,
      admitted: 1
    },
    {
      name: "gpu-stopped",
      tenant: null,
      cohort: "gpu-platform",
      active: false,
      reason: "Stopped",
      message: "is stopped",
      gpuQuota: 2,
      gpusUsed: 0,
      gpusBorrowed: 0,
      waiting: 0,
      admitted: 0
    },
    {
      name: "gpu-team-b",
      tenant: "team-b",
      cohort: "gpu-platform",
      active: true,
      gpuQuota: 8,
      gpusUsed: 9,
      gpusBorrowed: 1,
      waiting: 2,
      admitted: 2
    }
  ],
  localQueues: [
    {
      namespace: "serve-a",
      name: "gpu-team-a",
      tenant: "team-a",
      clusterQueue: "gpu-shared",
      active: true,
      gpusUsed: 1,
      waiting: 1,
      admitted: 1
    },
    {
      namespace: "train-b",
      name: "gpu-team-b",
      tenant: "team-b",
      clusterQueue: "gpu-team-b",
      active: true,
      gpusUsed: 9,
      waiting: 2,
      admitted: 2
    }
  ]
} satisfies QueueList;

export const WAITING = {
  sources: {
    quotaPolicies: {
      state: "answered"
    },
    workloads: {
      state: "answered"
    }
  },
  truncated: false,
  workloads: [
    {
      namespace: "serve-a",
      name: "job-just-made",
      tenant: "team-a",
      queue: "gpu-team-a",
      ownerKind: "Job",
      ownerName: "just-made",
      gpus: 1,
      priority: 0,
      stage: "queued",
      reason: "",
      message: "",
      createdAt: "2026-12-28T13:20:19Z",
      since: null
    },
    {
      namespace: "serve-a",
      name: "job-reranker",
      tenant: "team-a",
      queue: "gpu-team-a",
      ownerKind: "Job",
      ownerName: "reranker",
      gpus: 4,
      priority: 0,
      stage: "queued",
      reason: "Pending",
      message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor a10g, 1 more needed",
      createdAt: "2026-12-28T13:20:19Z",
      since: "2026-12-28T13:06:19Z"
    },
    {
      namespace: "train-b",
      name: "job-finetune-big",
      tenant: "team-b",
      queue: "gpu-team-b",
      ownerKind: "Job",
      ownerName: "finetune-big",
      gpus: 4,
      priority: 0,
      stage: "queued",
      reason: "Pending",
      message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor a10g, 4 more needed",
      createdAt: "2026-12-28T13:20:19Z",
      since: "2026-12-28T12:33:19Z"
    },
    {
      namespace: "train-b",
      name: "job-sweep",
      tenant: "team-b",
      queue: "gpu-team-b",
      ownerKind: "Job",
      ownerName: "sweep",
      gpus: 1,
      priority: 0,
      stage: "deactivated",
      reason: "Pending",
      message: "The workload is deactivated",
      createdAt: "2026-12-28T13:20:19Z",
      since: "2026-12-28T11:50:19Z"
    }
  ]
} satisfies WaitingList;

export const TRAINING = {
  sources: {
    quotaPolicies: {
      state: "answered"
    },
    trainingJobs: {
      state: "answered"
    }
  },
  truncated: false,
  jobs: [
    {
      namespace: "serve-a",
      name: "embed-tune",
      tenant: "team-a",
      queue: "gpu-team-a",
      phase: "Running",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T12:50:19Z",
      runningAt: "2026-12-28T12:51:19Z",
      admitToRunningSeconds: "12.000",
      phaseSince: "2026-12-28T12:51:19Z"
    },
    {
      namespace: "serve-a",
      name: "just-made",
      tenant: "team-a",
      queue: "gpu-team-a",
      phase: "",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: null,
      runningAt: null,
      admitToRunningSeconds: null,
      phaseSince: null
    },
    {
      namespace: "serve-a",
      name: "reranker",
      tenant: "team-a",
      queue: "gpu-team-a",
      phase: "Pending",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 4,
      gpus: 4,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: null,
      runningAt: null,
      admitToRunningSeconds: null,
      phaseSince: "2026-12-28T13:05:19Z"
    },
    {
      namespace: "train-b",
      name: "ddp",
      tenant: "team-b",
      queue: "gpu-team-b",
      phase: "Running",
      gpuClass: "a10g",
      pods: 2,
      gpusPerPod: 4,
      gpus: 8,
      distributed: true,
      readyRanks: 2,
      maxRestarts: 2,
      attempts: [
        {
          number: 1,
          state: "Stopped",
          trigger: "NodeFault",
          nodes: [
            "gpu-node-4"
          ],
          createdAt: "2026-12-28T10:00:19Z",
          allRanksReadyAt: null,
          failureObservedAt: "2026-12-28T11:10:19Z",
          stopConfirmedAt: "2026-12-28T11:15:19Z"
        },
        {
          number: 2,
          state: "Active",
          nodes: [
            "gpu-node-2",
            "gpu-node-3"
          ],
          createdAt: "2026-12-28T11:20:19Z",
          allRanksReadyAt: "2026-12-28T11:21:19Z",
          failureObservedAt: null,
          stopConfirmedAt: null
        }
      ],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T11:20:19Z",
      runningAt: "2026-12-28T11:21:19Z",
      admitToRunningSeconds: "41.200",
      phaseSince: "2026-12-28T11:21:19Z"
    },
    {
      namespace: "train-b",
      name: "distill",
      tenant: "team-b",
      queue: "gpu-team-b",
      phase: "Failed",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T08:20:19Z",
      runningAt: "2026-12-28T08:21:19Z",
      admitToRunningSeconds: null,
      phaseSince: "2026-12-28T08:40:19Z"
    },
    {
      namespace: "train-b",
      name: "eval",
      tenant: "team-b",
      queue: "gpu-team-b",
      phase: "Running",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T13:08:19Z",
      runningAt: "2026-12-28T13:09:19Z",
      admitToRunningSeconds: "9.500",
      phaseSince: "2026-12-28T13:09:19Z"
    },
    {
      namespace: "train-b",
      name: "finetune-big",
      tenant: "team-b",
      queue: "gpu-team-b",
      phase: "Pending",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 4,
      gpus: 4,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: null,
      runningAt: null,
      admitToRunningSeconds: null,
      phaseSince: "2026-12-28T12:32:19Z"
    },
    {
      namespace: "train-b",
      name: "tokenize",
      tenant: "team-b",
      queue: "gpu-team-b",
      phase: "Succeeded",
      gpuClass: "a10g",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      distributed: false,
      readyRanks: null,
      maxRestarts: 0,
      attempts: [],
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T03:20:19Z",
      runningAt: "2026-12-28T03:21:19Z",
      admitToRunningSeconds: null,
      phaseSince: "2026-12-28T05:00:19Z"
    }
  ]
} satisfies TrainingList;

export const QUOTAS = {
  sources: {
    clusterQueues: {
      state: "answered"
    },
    quotaPolicies: {
      state: "answered"
    },
    resourceQuotas: {
      state: "answered"
    }
  },
  truncated: false,
  quotas: [
    {
      name: "serve-a",
      tenant: "team-a",
      namespace: "serve-a",
      gpuClass: "a10g",
      gpuLimit: 4,
      gpusUsed: 3,
      usedFrom: "resourceQuota",
      requestsPerMinute: 600,
      burst: 60,
      phase: "Synced",
      phaseSince: "2026-12-22T07:20:19Z"
    },
    {
      name: "train-b",
      tenant: "team-b",
      namespace: "train-b",
      gpuClass: "a10g",
      gpuLimit: 8,
      gpusUsed: 9,
      usedFrom: "clusterQueue",
      requestsPerMinute: null,
      burst: null,
      phase: "Synced",
      phaseSince: "2026-12-22T07:20:19Z"
    },
    {
      name: "serve-c",
      tenant: "team-c",
      namespace: "serve-c",
      gpuClass: "a10g",
      gpuLimit: 1,
      gpusUsed: null,
      usedFrom: "resourceQuota",
      requestsPerMinute: 600,
      burst: 60,
      phase: "Degraded",
      reason: "QuotaConflict",
      message: "a ResourceQuota of that name exists already",
      phaseSince: "2026-12-28T13:00:19Z"
    }
  ]
} satisfies QuotaList;

export const RECOVERY = {
  sources: {
    recoveryTests: {
      state: "answered"
    }
  },
  truncated: false,
  tests: [
    {
      namespace: "serve-a",
      name: "bad-node",
      scenario: "DegradedNode",
      targetKind: "NodeHealth",
      targetName: "gpu-node-4",
      phase: "Refused",
      verdict: null,
      reason: "nobody watched the target for 40 seconds",
      windowSeconds: 600,
      recoversWithinSeconds: 180,
      observedUnhealthy: false,
      recoveredAtSeconds: null,
      relapsedAtSeconds: null,
      createdAt: "2026-12-28T13:20:19Z",
      startedAt: null,
      lastObservedAt: null
    },
    {
      namespace: "serve-a",
      name: "kill-chat",
      scenario: "ServingPodKilled",
      targetKind: "InferenceDeployment",
      targetName: "chat",
      targetNamespace: "serve-a",
      phase: "Complete",
      verdict: "Recovered",
      windowSeconds: 600,
      recoversWithinSeconds: 180,
      observedUnhealthy: true,
      recoveredAtSeconds: 94,
      relapsedAtSeconds: null,
      createdAt: "2026-12-28T13:20:19Z",
      startedAt: "2026-12-27T14:00:19Z",
      lastObservedAt: "2026-12-27T14:10:19Z"
    },
    {
      namespace: "serve-a",
      name: "kill-chat-late",
      scenario: "ServingPodKilled",
      targetKind: "InferenceDeployment",
      targetName: "chat",
      targetNamespace: "serve-a",
      phase: "Complete",
      verdict: "NotRecovered",
      windowSeconds: 600,
      recoversWithinSeconds: 180,
      observedUnhealthy: true,
      recoveredAtSeconds: 240,
      relapsedAtSeconds: null,
      createdAt: "2026-12-28T13:20:19Z",
      startedAt: "2026-12-27T22:20:19Z",
      lastObservedAt: "2026-12-27T22:30:19Z"
    },
    {
      namespace: "serve-a",
      name: "watching",
      scenario: "ServingPodKilled",
      targetKind: "InferenceDeployment",
      targetName: "chat",
      targetNamespace: "serve-a",
      phase: "Observing",
      verdict: null,
      windowSeconds: 600,
      recoversWithinSeconds: 180,
      observedUnhealthy: false,
      recoveredAtSeconds: null,
      relapsedAtSeconds: null,
      createdAt: "2026-12-28T13:20:19Z",
      startedAt: "2026-12-28T13:19:19Z",
      lastObservedAt: "2026-12-28T13:20:19Z"
    }
  ]
} satisfies RecoveryList;

export const DEPLOYMENT = {
  sources: {
    deployment: {
      state: "answered"
    }
  },
  deployment: {
    namespace: "serve-a",
    name: "chat",
    model: "llama-3.1-8b",
    generation: 1,
    observedGeneration: 1,
    deleting: false,
    phase: "Ready",
    desiredReplicas: null,
    readyReplicas: 2,
    createdAt: "2026-12-28T13:20:46Z",
    phaseSince: "2026-12-28T06:40:46Z",
    engine: {
      kind: "vllm",
      profile: "v0.27.1-a10g",
      modelRevision: "0e9e39f249a16976918f6564b8830bc894c89659",
      rollout: "Surge",
      gpuClass: "a10g",
      gpusPerReplica: 1
    },
    release: {
      owner: "control-api",
      id: "r7",
      generation: 1,
      current: true,
      previousId: "r6"
    },
    autoscaling: {
      minReplicas: 1,
      maxReplicas: 4,
      targetWaitingPerReplica: 8,
      targetKVCacheUsagePercent: 80,
      lastReading: {
        desiredReplicas: 2,
        enginesRead: 2,
        waitingRequests: 0,
        kvCacheUsagePercent: 12,
        lastScaleTime: "2026-12-28T05:00:46Z",
        scaleDownSince: null
      }
    },
    routing: {},
    admission: null,
    conditions: [
      {
        type: "Available",
        status: "True",
        reason: "MinimumReplicasAvailable",
        message: "ok",
        observedGeneration: 0,
        lastTransitionTime: "2026-12-28T06:40:46Z"
      }
    ]
  }
} satisfies DeploymentAnswer;

export const TENANTS = [
  {
    id: "team-a",
    displayName: "Assistant team",
    createdAt: "2026-12-28T13:20:39.259379Z",
    createdBy: "rig"
  },
  {
    id: "team-b",
    displayName: "Code team",
    createdAt: "2026-12-28T13:20:39.27884Z",
    createdBy: "rig"
  },
  {
    id: "team-c",
    displayName: "Search team",
    createdAt: "2026-12-28T13:20:39.28978Z",
    createdBy: "rig"
  }
] satisfies Tenant[];

export const KEYS = {
  truncated: false,
  keys: [
    {
      id: "98a43c02-09c0-4f23-81bf-481e05563aa6",
      keyPrefix: "gpk_GKQh53",
      scopes: [
        "inference"
      ],
      status: "active",
      createdAt: "2026-12-28T13:20:39.388047Z",
      revokedAt: null,
      createdBy: "rig"
    },
    {
      id: "54d746ec-398d-4a50-9318-da5dddcd3e5d",
      keyPrefix: "gpk_B30M2y",
      scopes: [
        "inference"
      ],
      status: "active",
      createdAt: "2026-12-28T13:20:39.364717Z",
      revokedAt: null,
      createdBy: "rig"
    },
    {
      id: "c474d041-c08d-487c-bb5c-7c5574045d57",
      keyPrefix: "gpk_XhnfPG",
      scopes: [
        "inference"
      ],
      status: "revoked",
      createdAt: "2026-12-28T13:20:39.301955Z",
      revokedAt: "2026-12-28T13:20:39.341908Z",
      createdBy: "rig",
      revokedBy: "rig"
    }
  ]
} satisfies KeyList;

export const SNAPSHOT = {
  databaseVersion: 4,
  publishedVersion: 4,
  publishedAt: "2026-12-28T13:21:23.517675Z",
  inStep: true,
  problem: null
} satisfies KeySnapshot;

export const USAGE_SOURCES = {
  truncated: false,
  sources: [
    {
      source: "gateway-0",
      configured: true,
      holdsInvoices: true,
      caughtUp: "2026-12-28T13:20:19.448906Z",
      stoppedAt: null
    },
    {
      source: "gateway-1",
      configured: true,
      holdsInvoices: true,
      caughtUp: "2026-12-28T13:19:59.448906Z",
      stoppedAt: null
    },
    {
      source: "gateway-old",
      configured: false,
      holdsInvoices: false,
      caughtUp: null,
      stoppedAt: "2026-12-08T13:20:39.451731Z"
    }
  ]
} satisfies Answer<"listUsageSources">;

export const GAPS = {
  truncated: false,
  gaps: [
    {
      from: "2026-12-25T14:00:00Z",
      to: "2026-12-25T14:12:00Z",
      source: "gateway-1",
      key: "overflow:1",
      records: 12,
      reason: "overflow"
    },
    {
      from: "2026-12-26T03:00:00Z",
      to: "2026-12-26T04:00:00Z",
      source: "gateway-0",
      key: "lost:2",
      records: null,
      reason: "ledger file replaced"
    }
  ]
} satisfies Answer<"listUsageGaps">;

export const SETTLEMENTS = {
  truncated: false,
  settlements: [
    {
      about: "gap",
      uncountedRequests: null,
      adjustment: "0.013",
      unit: "USD",
      settledAt: "2026-12-28T13:20:39.479672Z",
      id: 1,
      source: "gateway-1",
      gapKey: "overflow:1",
      reason: "twelve records lost while the disk was full",
      settledBy: "rig"
    }
  ]
} satisfies Answer<"listSettlements">;

export const INVOICES = {
  source: {
    state: "answered"
  },
  truncated: false,
  invoices: [
    {
      windowFrom: "2026-12-27T00:00:00Z",
      windowTo: "2026-12-28T00:00:00Z",
      status: "RECONCILED",
      final: true,
      totalUsd: "0.02",
      totalKrw: "29"
    },
    {
      windowFrom: "2026-12-26T00:00:00Z",
      windowTo: "2026-12-27T00:00:00Z",
      status: "OPEN",
      final: false,
      totalUsd: null,
      totalKrw: null
    },
    {
      windowFrom: "2026-12-25T00:00:00Z",
      windowTo: "2026-12-26T00:00:00Z",
      status: "SETTLED",
      final: true,
      totalUsd: "0.03",
      totalKrw: "43"
    },
    {
      windowFrom: "2026-12-24T00:00:00Z",
      windowTo: "2026-12-25T00:00:00Z",
      status: "RECONCILED",
      final: true,
      totalUsd: "0.02",
      totalKrw: "29"
    }
  ]
} satisfies InvoiceList;

export const INVOICE = {
  source: {
    state: "answered"
  },
  invoice: {
    tenant: "team-a",
    windowFrom: "2026-12-25T00:00:00Z",
    windowTo: "2026-12-26T00:00:00Z",
    status: "SETTLED",
    final: true,
    totalUsd: "0.03",
    totalKrw: "43",
    priceVersion: 1,
    requests: 120,
    inputTokens: 115260,
    outputTokens: 31260,
    amountUsdExact: "0.031734400000",
    fx: {
      rateDate: "2026-12-25",
      krwPerUsd: "1430",
      source: "rig",
      sourceDate: "2026-12-25"
    },
    vatIncluded: false,
    byModel: [
      {
        model: "embed",
        lines: 30,
        inputTokens: 28860,
        outputTokens: 7860,
        amountUsdExact: "0.000734400000"
      },
      {
        model: "llama-3.1-8b",
        lines: 90,
        inputTokens: 86400,
        outputTokens: 23400,
        amountUsdExact: "0.018000000000"
      }
    ],
    byAccuracy: [
      {
        accuracy: "engine_final",
        lines: 120,
        inputTokens: 115260,
        outputTokens: 31260,
        amountUsdExact: "0.018734400000"
      }
    ],
    settlements: [
      {
        about: "gap",
        uncountedRequests: null,
        adjustment: "0.013",
        unit: "USD",
        settledAt: "2026-12-28T13:20:39.479672Z",
        id: 1,
        source: "gateway-1",
        gapKey: "overflow:1",
        reason: "twelve records lost while the disk was full"
      }
    ]
  }
} satisfies InvoiceAnswer;

export const OWN_TRAINING = {
  truncated: false,
  items: [
    {
      name: "embed-tune",
      queue: "gpu-team-a",
      state: "RUNNING",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      readyRanks: null,
      attempts: 0,
      maxRestarts: 0,
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: "2026-12-28T12:50:19Z",
      runningAt: "2026-12-28T12:51:19Z",
      secondsToStart: "12.000",
      changedAt: "2026-12-28T12:51:19Z",
      reason: null
    },
    {
      name: "just-made",
      queue: "gpu-team-a",
      state: "WAITING",
      pods: 1,
      gpusPerPod: 1,
      gpus: 1,
      readyRanks: null,
      attempts: 0,
      maxRestarts: 0,
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: null,
      runningAt: null,
      secondsToStart: null,
      changedAt: null,
      reason: {
        code: "NOT_PICKED_UP",
        message: "The platform has not looked at it yet.",
        action: "Wait a minute. If it stays like this, tell a platform administrator the job's name."
      }
    },
    {
      name: "reranker",
      queue: "gpu-team-a",
      state: "WAITING",
      pods: 1,
      gpusPerPod: 4,
      gpus: 4,
      readyRanks: null,
      attempts: 0,
      maxRestarts: 0,
      createdAt: "2026-12-28T13:20:19Z",
      admittedAt: null,
      runningAt: null,
      secondsToStart: null,
      changedAt: "2026-12-28T13:05:19Z",
      reason: {
        code: "WAITING_FOR_QUOTA",
        message: "It is in its queue and has no GPUs yet.",
        action: "Wait. It starts by itself when the queue has room. Stopping another job of your tenant can make room."
      }
    }
  ]
} satisfies Answer<"listTenantTraining">;

export const OWN_QUEUES = {
  truncated: false,
  items: [
    {
      name: "gpu-team-a",
      state: "OPEN",
      gpusUsed: 1,
      waiting: 1,
      admitted: 1,
      message: null
    }
  ]
} satisfies Answer<"listTenantQueues">;

export const OWN_QUOTA = {
  state: "ACTIVE",
  gpuLimit: 4,
  gpusUsed: 3,
  usedFrom: "NAMESPACE",
  requestsPerMinute: 600,
  burst: 60,
  message: null
} satisfies TenantQuota;
