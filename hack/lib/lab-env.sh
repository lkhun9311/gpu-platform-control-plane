# shellcheck shell=bash
# The lab's coordinates: the account paid runs launch in, and the bucket and key that hold the Terraform state.
#
# This repository is public, and these values used to be typed into each runner as defaults.
# They now come from the environment, or from a file outside the repository, and a runner that finds neither refuses.
#
#   . hack/lib/lab-env.sh
#   lab_env_load LAB_ACCOUNT [STATE_BUCKET STATE_KMS] || exit 1
#
# The file is ${GPUAAS_LAB_ENV:-$HOME/.config/gpuaas/lab.env}, in the shape of hack/lab.env.example.
#
# LAB_ACCOUNT is the expected account that each runner compares with `aws sts get-caller-identity`.
# It must never be filled from that call: a guard that reads its expected value from what it checks accepts any account.
# A value set in the environment wins over the file, so a one-off override needs no edit to the file.

# lab_env_load NAME...: sets each NAME from the environment or the file, or prints which is missing and returns 1.
lab_env_load() {
  local file="${GPUAAS_LAB_ENV:-$HOME/.config/gpuaas/lab.env}" v missing=() mode shown
  # Messages name the file from ~, because a runner's log is archived and a home directory names its owner.
  shown="${file/#"$HOME"/\~}"
  for v in "$@"; do
    [[ -n "${!v:-}" ]] || missing+=("$v")
  done
  if ((${#missing[@]})) && [[ -f "$file" ]]; then
    # The file is sourced as shell, so whoever can write it runs commands in every paid runner that loads it.
    # A file someone else owns, or that its group or others can write, is therefore refused before it is read.
    # The mode is that of the file a symlink points at, since the link's own mode is always 777.
    mode="$(stat -L -c %a "$file" 2>/dev/null || stat -L -f %Lp "$file" 2>/dev/null)"
    if [[ ! -O "$file" ]]; then
      printf 'lab-env: %s is not owned by %s, so it is not read; chown it or set the values in the environment\n' \
        "$shown" "$(id -un)" >&2
      return 1
    fi
    if [[ ! "$mode" =~ ^[0-7]+$ ]]; then
      printf 'lab-env: the mode of %s could not be read, so it is not read\n' "$shown" >&2
      return 1
    fi
    if (((8#$mode) & 8#022)); then
      printf 'lab-env: %s is writable by its group or others (mode %s), so it is not read; chmod 600 it\n' "$shown" "$mode" >&2
      return 1
    fi
    # The file names the account and the state key, so anyone else on the machine able to read it is told so.
    if (((8#$mode) & 8#077)); then
      printf 'lab-env: WARNING: %s has mode %s; chmod 600 it\n' "$shown" "$mode" >&2
    fi
    # The file is read in a subshell, one name at a time, so it sets nothing in the caller but the names asked for.
    # Its errors are left on stderr, because a broken file would otherwise read as a missing value.
    for v in "${missing[@]}"; do
      # shellcheck source=/dev/null
      printf -v "$v" '%s' "$(set -a && . "$file" >/dev/null && printf '%s' "${!v:-}")"
      export "${v?}"
    done
  fi
  missing=()
  for v in "$@"; do
    [[ -n "${!v:-}" ]] || missing+=("$v")
  done
  if ((${#missing[@]})); then
    printf 'lab-env: %s is not set; export it or put it in %s (see hack/lab.env.example)\n' "${missing[*]}" "$shown" >&2
    return 1
  fi
  # A typo in the account would refuse every run with a message about the credentials, which points at the wrong thing.
  if [[ -n "${LAB_ACCOUNT:-}" && ! "$LAB_ACCOUNT" =~ ^[0-9]{12}$ ]]; then
    printf 'lab-env: LAB_ACCOUNT is not a twelve-digit account number; check %s or the environment\n' "$shown" >&2
    return 1
  fi
  # Terraform's allowed_account_ids has no default any more, so a runner that applies the stacks hands it the same account.
  if [[ -n "${LAB_ACCOUNT:-}" && -z "${TF_VAR_allowed_account_ids:-}" ]]; then
    export TF_VAR_allowed_account_ids="[\"$LAB_ACCOUNT\"]"
  fi
  return 0
}
