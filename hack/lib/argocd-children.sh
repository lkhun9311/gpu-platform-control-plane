#!/usr/bin/env bash
# Sourced by hack/eks-gitops-runbook.sh, which waits for these Applications, and by hack/lib/studies-session.sh, which
# refuses a paid session when the main branch declares others.

# argocd_children DIR: the names of the Applications in DIR's files other than the root, one on each line.
# It reads every file, one that the kustomization does not list included.
argocd_children() {
  grep -h '^  name:' "$1"/*.yaml 2>/dev/null | awk '{print $2}' | grep -v '^gpu-platform-root$' | sort -u
}
