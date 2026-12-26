# Integration phase budgets shared by run.sh and the EKS session's admission check; sourced, never run.
# shellcheck shell=bash

budget_of() {
  case "$1" in trace-bill) echo 2400 ;; ha) echo 2400 ;; linger) echo 4800 ;; redis) echo 1500 ;; gitops) echo 1800 ;; canary) echo 0 ;; esac
}
