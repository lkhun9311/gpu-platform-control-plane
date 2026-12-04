#!/usr/bin/env bash
# Runs the GPU case (hack/prefix-route/2026-12-04-gpu-case/README.md) on the two GPU nodes the session qualified.
#
# Called by hack/eks-gitops-session.sh with STUDY=gpucase, inside the armed lifecycle, in three phases:
#   routing  four frozen cells of the prefix study, LeastQueue and PrefixAffinity on shared-941 and shared-942,
#            through the study's own runner, scored for P1 to P5 by score_routing.py;
#   triton   Triton's vLLM backend against plain vLLM (triton.sh);
#   owui     Open WebUI through the gateway (owui-eks.sh), last, because it pauses Argo and changes the gateway's flags.
# A phase that stops is recorded and the next still runs if the deadline allows, so one failure does not waste the cards.
# It buys nothing and destroys nothing.
#
# Environment:
#   CONTEXT, EXDIR, STUDY_DEADLINE   as for prefix-route-study/run.sh
#   TEARDOWN_RESERVE                 seconds kept before STUDY_DEADLINE (default 2400; the session passes 600)
#   GPUCASE_PHASES                   the phases to run, in order (default "routing triton owui")
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
PHASES="${GPUCASE_PHASES:-routing triton owui}"
# The session's PREFIX_GPU_BUDGET for STUDY=gpucase counts these two, so they are kept free while the routing cells run.
TRITON_BUDGET=3000
OWUI_BUDGET=900
CELLS="shared-941:LeastQueue shared-941:PrefixAffinity shared-942:LeastQueue shared-942:PrefixAffinity"
OUT="$EXDIR/gpu-case"
mkdir -p "$OUT"
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/run.log"; }
git -C "$REPO" rev-parse HEAD >"$OUT/tooling-commit.txt" 2>&1
summary=()

for phase in $PHASES; do
  case "$phase" in
    routing)
      log "routing: $CELLS"
      if PREFIX_CELLS="$CELLS" CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$STUDY_DEADLINE" \
        TEARDOWN_RESERVE=$((TEARDOWN_RESERVE + TRITON_BUDGET + OWUI_BUDGET)) "$REPO/hack/eks-serve/prefix-route-study/run.sh" \
        >>"$OUT/run.log" 2>&1; then
        log "routing: the four cells ran"
      else
        log "routing stopped: $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
      fi
      # shellcheck disable=SC2086
      python3 -I "$HERE/score_routing.py" "$EXDIR/prefix-route-study" ${SCORE_ARGS:-} >"$OUT/routing-verdict.txt" 2>"$OUT/routing-score.err"
      summary+=("routing: $(head -1 "$OUT/routing-verdict.txt" 2>/dev/null || echo 'no verdict')")
      # The cards are released for the next phase; the engines' objects are kept in engines-applied.yaml for owui.
      k -n prefix-route delete inferencedeployment qwen-a qwen-b --wait=true >>"$OUT/run.log" 2>&1
      k -n prefix-route wait --for=delete pod -l 'app.kubernetes.io/instance in (qwen-a,qwen-b)' --timeout=300s >>"$OUT/run.log" 2>&1
      ;;
    triton)
      end=$((STUDY_DEADLINE - TEARDOWN_RESERVE - OWUI_BUDGET))
      if (($(date +%s) + 1800 > end)); then
        summary+=("triton: not started, too little time before the deadline")
        continue
      fi
      if CONTEXT="$CONTEXT" OUT="$OUT/triton" DEADLINE="$end" bash "$HERE/triton.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("triton: both rounds ran")
      else
        summary+=("triton stopped: $(cat "$OUT/triton/STOPPED" 2>/dev/null || echo 'no reason recorded')")
      fi
      ;;
    owui)
      end=$((STUDY_DEADLINE - TEARDOWN_RESERVE))
      if (($(date +%s) + 600 > end)); then
        summary+=("owui: not started, too little time before the deadline")
        continue
      fi
      if CONTEXT="$CONTEXT" OUT="$OUT/owui" DEADLINE="$end" EXDIR="$EXDIR" bash "$HERE/owui-eks.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("owui: every scenario check passed")
      else
        summary+=("owui: $(tail -1 "$OUT/owui/scenarios.txt" 2>/dev/null || cat "$OUT/owui/STOPPED" 2>/dev/null || echo 'stopped, no reason recorded')")
      fi
      ;;
    *) log "unknown phase $phase"; summary+=("$phase: unknown, skipped") ;;
  esac
done

{
  echo "gpu case: $(printf '%s; ' "${summary[@]}")"
  cat "$OUT/routing-verdict.txt" 2>/dev/null
  cat "$OUT/triton/triton-table.txt" 2>/dev/null
} >"$OUT/verdict.txt"
cat "$OUT/verdict.txt" | tee -a "$OUT/run.log"
grep -q 'stopped\|not started' "$OUT/verdict.txt" && { head -1 "$OUT/verdict.txt" >"$OUT/STOPPED"; exit 1; }
exit 0
