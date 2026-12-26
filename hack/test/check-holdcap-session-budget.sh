#!/usr/bin/env bash
#
# Runs hack/eks-gitops-session.sh with STUDY=holdcap against stub tools, to show its deadline covers every cell the
# chosen study runs: six for run 3's registration, eighteen for the repeat (#783).
#
#   bash hack/test/check-holdcap-session-budget.sh
#
# The TTL check sits ahead of every cloud call, so a session is run up to it for free.
# Every stub fails except the version queries the session records, so a session that passed the check would stop at
# its first real call rather than reach AWS; the test tells the two apart by the check's own message.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/home"
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
case "$(basename "$0") $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  # The credential's expiry, STUB_CRED_MINUTES from now; the default outlives any session here.
  "aws configure export-credentials"*)
    printf '{"Version": 1, "Expiration": "%s"}\n' "$(date -u -d "+${STUB_CRED_MINUTES:-900} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  *) echo "stub $(basename "$0") refuses $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/stub"
for t in aws terraform kubectl helm gh; do ln -s stub "$work/bin/$t"; done

# The session runs from a copy holding only what it sources, because it puts the checkout's bin/ ahead of PATH and a
# tool there would answer in a stub's place.
repo="$work/repo"
mkdir -p "$repo/hack/lib" "$repo/hack/eks-integration" "$repo/hack/eks-serve/holdcap-study"
cp hack/eks-gitops-session.sh "$repo/hack/"
cp hack/eks-integration/budgets.sh "$repo/hack/eks-integration/"
cp hack/lib/lab-env.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/claim-volumes.sh hack/lib/restart-session.sh hack/lib/phase-supervisor.sh \
  hack/lib/train-session.sh hack/lib/gpu-ttl.sh "$repo/hack/lib/"
# The lab's coordinates come from outside the repository, so the session's HOME holds a lab file of documented fakes.
mkdir -p "$work/home/.config/gpuaas" &&
  printf '%s\n' LAB_ACCOUNT=111122223333 STATE_BUCKET=gpu-platform-tfstate-111122223333 \
    STATE_KMS=arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000000 >"$work/home/.config/gpuaas/lab.env" &&
  chmod 600 "$work/home/.config/gpuaas/lab.env" || exit 1
cp hack/eks-serve/holdcap-study/lib.sh "$repo/hack/eks-serve/holdcap-study/"

# session <ttl minutes> <study id> runs the session to its TTL check and prints what it said.
# HOME is a scratch directory because the session puts ~/.local/bin ahead of PATH, where the real aws may live.
# The environment is emptied too, so no profile or token of this machine's reaches a stub or a real tool.
session() {
  # shellcheck disable=SC2086 # EXTRA_ENV is a list of NAME=value words a test adds.
  env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CRED_MINUTES="${STUB_CRED_MINUTES:-900}" SESSION_CONFIRM=yes ${EXTRA_ENV:-} \
    INTEGRATION_PHASES="${INTEGRATION_PHASES:-trace-bill ha}" \
    AWS_PROFILE=stub EGRESS_CIDR=192.0.2.1/32 STUDY=holdcap TTL_MINUTES="$1" STUDY_ID="$2" EXDIR="$work/ex-$1-$2" \
    timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1
}

# The repeat's 18 cells of 1,500s, with the node, plugin, readiness, setup and scale-down waits and the hour for the
# build and destroy, need 590 minutes; run 3's six need 290.
out="$(session 300 holdcap-product-repeat-2026-12-06)"
if grep -q "needs TTL_MINUTES of at least 590" <<<"$out"; then
  ok "the repeat refuses a 300-minute TTL that covers only six cells"
else
  bad "the repeat did not ask for 590 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 590 holdcap-product-repeat-2026-12-06)"
if ! grep -q "needs TTL_MINUTES" <<<"$out"; then
  ok "the repeat passes the TTL check at 590 minutes, and stops at the stub: $(grep -m1 -o "stub gh refuses" <<<"$out")"
else
  bad "the repeat refused 590 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 300 holdcap-product-transfer-bound-off-2026-10-21)"
if ! grep -q "needs TTL_MINUTES" <<<"$out"; then
  ok "run 3's registration still fits in 300 minutes"
else
  bad "run 3's registration refused 300 minutes: $(grep -m1 FATAL <<<"$out")"
fi
# A session of the split repeat runs six cells, so it needs what run 3 needed, not the repeat's 590.
out="$(session 290 holdcap-product-split-2026-12-07-r1)"
if ! grep -q "needs TTL_MINUTES" <<<"$out"; then
  ok "a split-repeat session fits in 290 minutes"
else
  bad "a split-repeat session refused 290 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 280 holdcap-product-split-2026-12-07-r3)"
if grep -q "needs TTL_MINUTES of at least 290" <<<"$out"; then
  ok "a split-repeat session refuses 280 minutes"
else
  bad "a split-repeat session did not ask for 290 minutes: $(grep -m1 FATAL <<<"$out")"
fi
# Session 4 replaces session 3 under the plan's 2026-12-09 amendment and needs what the others need; a fifth is not registered.
out="$(session 290 holdcap-product-split-2026-12-07-r4)"
if ! grep -q "needs TTL_MINUTES" <<<"$out" && ! grep -q "is not a registered run" <<<"$out"; then
  ok "split-repeat session 4 is registered and fits in 290 minutes"
else
  bad "split-repeat session 4 was refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 290 holdcap-product-split-2026-12-07-r5)"
if grep -q "STUDY_ID=holdcap-product-split-2026-12-07-r5 is not a registered run" <<<"$out"; then
  ok "an unregistered fifth split session is refused"
else
  bad "an unregistered fifth split session was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 600 no-such-study)"
if grep -q "STUDY_ID=no-such-study is not a registered run" <<<"$out"; then
  ok "an unknown study is refused before anything is bought"
else
  bad "an unknown study was not refused: $(grep -m1 FATAL <<<"$out")"
fi

# The GPU-hours-saved study runs nine cells of 1,200 s, which with the same waits need exactly 320 minutes, and its
# registration computed the $10 ceiling for that TTL, the registered Spot ceiling and g5.xlarge, so it refuses more of any.
saved=gpu-hours-saved-2026-12-12
# passed succeeds when the session got past every gate to its first real call, which the stub gh refuses.
passed() { grep -q "stub gh refuses" <<<"$1" && ! grep "FATAL" <<<"$1" | grep -qv "stub gh refuses"; }
out="$(session 320 $saved)"
if passed "$out"; then
  ok "the saved study passes its gates at 320 minutes with the default ceiling, and stops at the stub"
else
  bad "the saved study was refused at 320 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 310 $saved)"
if grep -q "needs TTL_MINUTES of at least 320" <<<"$out"; then
  ok "the saved study refuses 310 minutes"
else
  bad "the saved study did not ask for 320 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 330 $saved)"
if grep -q "computed its cost ceiling for TTL_MINUTES of at most 320" <<<"$out"; then
  ok "the saved study refuses a TTL its cost ceiling was not computed for"
else
  bad "the saved study accepted 330 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=MAX_SPOT_PRICE=0.80 session 320 $saved)"
if grep -q "registers a Spot ceiling of \$0.68" <<<"$out"; then
  ok "the saved study refuses a Spot ceiling above its registered one"
else
  bad "the saved study accepted MAX_SPOT_PRICE=0.80: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=MAX_SPOT_PRICE=0.65 session 320 $saved)"
if passed "$out"; then
  ok "the saved study accepts a Spot ceiling below its registered one"
else
  bad "the saved study refused MAX_SPOT_PRICE=0.65: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=SERVE_INSTANCE_TYPE=g5.2xlarge session 320 $saved)"
if grep -q "registers g5.xlarge" <<<"$out"; then
  ok "the saved study refuses a card type its price was not registered for"
else
  bad "the saved study accepted g5.2xlarge: $(grep -m1 FATAL <<<"$out")"
fi
# The hold-cap runs keep the 1.00 default, which the saved study's 0.68 must not have replaced.
out="$(EXTRA_ENV=MAX_SPOT_PRICE=0.95 session 290 holdcap-product-split-2026-12-07-r4)"
if passed "$out"; then
  ok "a hold-cap run still accepts a ceiling above the saved study's"
else
  bad "a hold-cap run refused MAX_SPOT_PRICE=0.95: $(grep -m1 FATAL <<<"$out")"
fi

# The capacity study runs 21 cells of 1,200 s, which with the same waits need exactly 560 minutes, and its registration
# computed the $20 ceiling for that TTL and the saved study's Spot ceiling and card.
capacity=holdcap-capacity-2026-12-12
out="$(session 560 $capacity)"
if passed "$out"; then
  ok "the capacity study passes its gates at 560 minutes with the default ceiling, and stops at the stub"
else
  bad "the capacity study was refused at 560 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 550 $capacity)"
if grep -q "needs TTL_MINUTES of at least 560" <<<"$out"; then
  ok "the capacity study refuses 550 minutes"
else
  bad "the capacity study did not ask for 560 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 570 $capacity)"
if grep -q "computed its cost ceiling for TTL_MINUTES of at most 560" <<<"$out"; then
  ok "the capacity study refuses a TTL its cost ceiling was not computed for"
else
  bad "the capacity study accepted 570 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=MAX_SPOT_PRICE=0.80 session 560 $capacity)"
if grep -q "registers a Spot ceiling of \$0.68" <<<"$out"; then
  ok "the capacity study refuses a Spot ceiling above its registered one"
else
  bad "the capacity study accepted MAX_SPOT_PRICE=0.80: $(grep -m1 FATAL <<<"$out")"
fi
# Its 560 minutes and the 40-minute destroy need a credential of 600 minutes, so one of 590 is refused.
out="$(STUB_CRED_MINUTES=590 session 560 $capacity)"
if grep -q "FATAL: STUDY=holdcap: the credential expires in" <<<"$out"; then
  ok "the capacity study refuses a credential that expires before its destroy"
else
  bad "a 590-minute credential was accepted for the capacity study: $(grep -m1 FATAL <<<"$out")"
fi

# The reproduction study runs 6 cells of 1,200 s, which with the same waits need exactly 260 minutes.
reproduce=holdcap-reproduce-2026-12-13
out="$(session 260 $reproduce)"
if passed "$out"; then
  ok "the reproduction study passes its gates at 260 minutes, and stops at the stub"
else
  bad "the reproduction study was refused at 260 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 250 $reproduce)"
if grep -q "needs TTL_MINUTES of at least 260" <<<"$out"; then
  ok "the reproduction study refuses 250 minutes"
else
  bad "the reproduction study did not ask for 260 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 270 $reproduce)"
if grep -q "computed its cost ceiling for TTL_MINUTES of at most 260" <<<"$out"; then
  ok "the reproduction study refuses a TTL its cost ceiling was not computed for"
else
  bad "the reproduction study accepted 270 minutes: $(grep -m1 FATAL <<<"$out")"
fi

# The price gate prices SERVE_INSTANCE_TYPE in gpu_single, so a hold-cap run that names another group is refused before
# anything is bought: the `gpu` group defaults to an On-Demand g4dn.12xlarge.
out="$(EXTRA_ENV=NODEGROUP=gpu session 260 $reproduce)"
if grep -q "FATAL: STUDY=holdcap buys one card in gpu_single; NODEGROUP=gpu" <<<"$out"; then
  ok "a hold-cap run refuses a node group the price gate did not price"
else
  bad "a hold-cap run accepted NODEGROUP=gpu: $(grep -m1 FATAL <<<"$out")"
fi

# The watchdog destroys the cluster with this machine's credential, so the study refuses one that expires first.
out="$(STUB_CRED_MINUTES=300 session 590 holdcap-product-repeat-2026-12-06)"
if grep -q "FATAL: STUDY=holdcap: the credential expires in" <<<"$out"; then
  ok "a credential that expires before the watchdog's destroy is refused"
else
  bad "a 300-minute credential was accepted for a 590-minute session: $(grep -m1 FATAL <<<"$out")"
fi
out="$(STUB_CRED_MINUTES=700 session 590 holdcap-product-repeat-2026-12-06)"
if ! grep -q "FATAL: STUDY=holdcap" <<<"$out"; then
  ok "a credential outliving the session and the destroy is accepted"
else
  bad "a 700-minute credential was refused for a 590-minute session: $(grep -m1 FATAL <<<"$out")"
fi

# INTEGRATION=yes adds its 5,400 s default to the card and to the TTL, so the capacity study then needs exactly 650.
out="$(EXTRA_ENV=INTEGRATION=yes session 650 $capacity)"
if passed "$out"; then
  ok "the capacity study with the integration phases passes its gates at 650 minutes, and stops at the stub"
else
  bad "the capacity study with the integration phases was refused at 650 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=INTEGRATION=yes session 640 $capacity)"
if grep -q "needs TTL_MINUTES of at least 650" <<<"$out"; then
  ok "the integration phases refuse a TTL without their budget"
else
  bad "the integration phases did not ask for 650 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=INTEGRATION=yes session 660 $capacity)"
if grep -q "computed its cost ceiling for TTL_MINUTES of at most 650" <<<"$out"; then
  ok "the integration phases raise the ceiling by their budget and no further"
else
  bad "the integration phases accepted 660 minutes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=INTEGRATION=yes session 590 holdcap-product-repeat-2026-12-06)"
if grep -q "INTEGRATION=yes is planned only after STUDY_ID=$capacity" <<<"$out"; then
  ok "the integration phases refuse a study they were not planned after"
else
  bad "the integration phases accepted another study: $(grep -m1 FATAL <<<"$out")"
fi
out="$(INTEGRATION_PHASES='trace-bill ha linger redis' EXTRA_ENV='INTEGRATION=yes INTEGRATION_BUDGET=11300' session 650 $capacity)"
if grep -q "INTEGRATION_BUDGET=11300 is less than 11400: phase budgets total 11100 and RELEASE_BUDGET_S=300" <<<"$out"; then
  ok "the integration budget reserves the study release before admitting the phases"
else
  bad "an integration budget without the release reserve was accepted: $(grep -m1 FATAL <<<"$out")"
fi
out="$(INTEGRATION_PHASES='trace-bill ha linger redis' EXTRA_ENV='INTEGRATION=yes INTEGRATION_BUDGET=11400' session 750 $capacity)"
if ! grep -q "INTEGRATION_BUDGET=11400 is less than" <<<"$out"; then
  ok "the phase budgets plus the study release reserve are accepted exactly"
else
  bad "the exact integration and release budget was refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=INTEGRATION=maybe session 560 $capacity)"
if grep -q "INTEGRATION must be yes or no" <<<"$out"; then
  ok "an INTEGRATION value other than yes or no is refused"
else
  bad "INTEGRATION=maybe was accepted: $(grep -m1 FATAL <<<"$out")"
fi

out="$(EXTRA_ENV=INTEGRATION_ONLY=yes session 560 $capacity)"
if grep -q "INTEGRATION_ONLY=yes requires INTEGRATION=yes" <<<"$out"; then
  ok "INTEGRATION_ONLY refuses to run without INTEGRATION=yes"
else
  bad "INTEGRATION_ONLY ran without INTEGRATION=yes: $(grep -m1 FATAL <<<"$out")"
fi
out="$(EXTRA_ENV=INTEGRATION_AFTER=true session 560 $capacity)"
if grep -q "INTEGRATION_AFTER requires INTEGRATION=yes" <<<"$out"; then
  ok "INTEGRATION_AFTER refuses to run without INTEGRATION=yes"
else
  bad "INTEGRATION_AFTER was ignored without INTEGRATION=yes: $(grep -m1 FATAL <<<"$out")"
fi

integration_only_env='INTEGRATION=yes INTEGRATION_ONLY=yes INTEGRATION_BUDGET=10200 INTEGRATION_AFTER=true INTEGRATION_AFTER_BUDGET=3600'
INTEGRATION_PHASES='trace-bill ha redis'
out="$(EXTRA_ENV="$integration_only_env" session 1 $capacity)"
integration_only_ttl="$(sed -n 's/.*needs TTL_MINUTES of at least \([0-9][0-9]*\).*/\1/p' <<<"$out" | sed -n '1p')"
if [[ -n "$integration_only_ttl" ]]; then
  ok "INTEGRATION_ONLY needs TTL_MINUTES of at least $integration_only_ttl"
else
  bad "INTEGRATION_ONLY did not report its TTL minimum: $(grep -m1 FATAL <<<"$out")"
fi
if [[ -n "$integration_only_ttl" ]]; then
  out="$(EXTRA_ENV="$integration_only_env" session "$integration_only_ttl" $capacity)"
  if passed "$out" && ! grep -q "needs TTL_MINUTES" <<<"$out"; then
    ok "INTEGRATION_ONLY passes every gate at its exact TTL minimum"
  else
    bad "INTEGRATION_ONLY was refused at its exact TTL minimum: $(grep -m1 FATAL <<<"$out")"
  fi
fi
if [[ -n "$integration_only_ttl" ]]; then
  integration_only_ceiling=$((integration_only_ttl + 30))
  out="$(EXTRA_ENV="$integration_only_env" session "$integration_only_ceiling" $capacity)"
  if passed "$out"; then
    ok "INTEGRATION_ONLY accepts 30 minutes of slack above its TTL minimum"
  else
    bad "INTEGRATION_ONLY refused its TTL minimum plus 30 minutes: $(grep -m1 FATAL <<<"$out")"
  fi
  out="$(EXTRA_ENV="$integration_only_env" session "$((integration_only_ceiling + 1))" $capacity)"
  if grep -q "INTEGRATION_ONLY TTL_MINUTES ceiling is $integration_only_ceiling; it is $((integration_only_ceiling + 1))" <<<"$out"; then
    ok "INTEGRATION_ONLY refuses 31 minutes of slack above its TTL minimum"
  else
    bad "INTEGRATION_ONLY accepted its TTL minimum plus 31 minutes: $(grep -m1 FATAL <<<"$out")"
  fi
fi
# The billing session on a real engine registered its own numbers, and a change to a wait would move the TTL it was priced for.
# docs/superpowers/specs/2026-12-26-billing-real-engine-registration.md
billing_env='INTEGRATION=yes INTEGRATION_ONLY=yes INTEGRATION_BUDGET=9900 INTEGRATION_AFTER=true INTEGRATION_AFTER_BUDGET=7200'
for want in 304:refused 305:accepted; do
  out="$(INTEGRATION_PHASES=trace-bill EXTRA_ENV="$billing_env" session "${want%%:*}" $capacity)"
  got=refused
  passed "$out" && got=accepted
  if [[ "$got" == "${want#*:}" ]]; then
    ok "the billing session's budgets are $got at TTL_MINUTES=${want%%:*}"
  else
    bad "the billing session's budgets are $got at TTL_MINUTES=${want%%:*}: $(grep -m1 FATAL <<<"$out")"
  fi
done
# Skipping the cells must shrink the card's time, so the same integration after the study asks for more minutes.
out="$(EXTRA_ENV="${integration_only_env/INTEGRATION_ONLY=yes/INTEGRATION_ONLY=no}" session 1 $capacity)"
with_cells_ttl="$(sed -n 's/.*needs TTL_MINUTES of at least \([0-9][0-9]*\).*/\1/p' <<<"$out" | sed -n '1p')"
if [[ -n "$integration_only_ttl" && -n "$with_cells_ttl" ]] && ((integration_only_ttl < with_cells_ttl)); then
  ok "INTEGRATION_ONLY leaves the cells out of the card's time ($integration_only_ttl against $with_cells_ttl minutes)"
else
  bad "INTEGRATION_ONLY asked for ${integration_only_ttl:-?} minutes, not fewer than the study's ${with_cells_ttl:-?}"
fi
out="$(EXTRA_ENV='INTEGRATION=yes INTEGRATION_ONLY=yes INTEGRATION_BUDGET=10199 INTEGRATION_AFTER=true INTEGRATION_AFTER_BUDGET=3600' session 560 $capacity)"
if grep -q "INTEGRATION_BUDGET=10199 is less than 10200" <<<"$out"; then
  ok "INTEGRATION_ONLY reserves the after-command budget before admitting the phases"
else
  bad "an integration-only budget without the after-command reserve was accepted: $(grep -m1 FATAL <<<"$out")"
fi
unset INTEGRATION_PHASES

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
