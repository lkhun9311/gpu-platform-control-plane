# shellcheck shell=bash
# redact_identifiers DIR: replaces the lab's identifiers in every file under DIR, in place, before DIR is archived.
#
# The account becomes <lab-account>, an instance id <instance-id>, a network resource id <vpc-id>, an EC2 host name
# ip-<ip>, any other IPv4 address <ip>, and a home directory <home>.
# The patterns are hack/check-lab-identifiers.py's own, so what this removes is exactly what that check refuses.
# With LAB_ACCOUNT set, every bare occurrence of that account goes too.
# It prints the number replaced per kind and never the values.
#
# Run it on the copy that will be committed, then write SHA256SUMS, because the checksums must describe the redacted bytes.
# A scorer that needs an address or an instance id has to read the run before this, not after.
redact_identifiers() {
  # The check behind it names a missing directory masked, so this one does not print the path it was given.
  [[ -n "${1:-}" ]] || { echo "redact_identifiers: no directory given" >&2; return 2; }
  python3 "$(dirname "${BASH_SOURCE[0]}")/../check-lab-identifiers.py" --redact "$1"
}
