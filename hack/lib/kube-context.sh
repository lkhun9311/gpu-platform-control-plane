# shellcheck shell=bash
# Names the cluster a probe acts on, so a probe never acts on whatever context happens to be current.
#
# Seven probes called kubectl bare, and they create and delete namespaces, queues and Pods.
# A paid session runs `aws eks update-kubeconfig`, which makes the paid cluster the machine's current context.
# hack/chaos-fr002b-backend-fallback.sh met this on 2026-09-21 and was given KCTX; this is that fix for its siblings.
#
# A caller sources it, calls kc_check before its first cluster call, and uses k in place of kubectl.
# It never calls `set`, never `cd`s and installs no traps: those belong to the caller.

# The cluster the probes were written against, named and not inherited.
KCTX=${KCTX:-kind-platform}

k() { kubectl --context "$KCTX" "$@"; }

# kc_check: 0 when KCTX may be used and its API server answers, else 1 with the reason on stderr.
# A context that is not a kind cluster needs ALLOW_NON_KIND_CONTEXT=1, since the probes break things on purpose.
kc_check() {
  case $KCTX in
    kind-*) ;;
    *)
      if [ "${ALLOW_NON_KIND_CONTEXT:-}" != 1 ]; then
        echo "refusing: context $KCTX is not a kind cluster, and this probe creates, deletes and breaks things; set ALLOW_NON_KIND_CONTEXT=1 to run it there" >&2
        return 1
      fi ;;
  esac
  # Asked first, so "not found" is never reported about a cluster this process cannot talk to.
  if ! k version --request-timeout=5s >/dev/null 2>&1; then
    echo "the cluster of context $KCTX does not answer; name the one to use with KCTX=" >&2
    return 1
  fi
}
