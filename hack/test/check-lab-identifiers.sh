#!/usr/bin/env bash
# Checks hack/check-lab-identifiers.py against a throwaway repository: each kind it must refuse, each look-alike it
# must let through, the allowlist's exact counts, and --redact.
#
# The made-up identifiers are assembled at run time, so this file holds none and needs no allowlist line of its own.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

check="$PWD/hack/check-lab-identifiers.py"
# The bare-account rule depends on what this machine knows, so each case below says it rather than inheriting it.
unset LAB_ACCOUNT
export GPUAAS_LAB_ENV="$work/no-lab.env"
acct="9999""88887777"
inst="i-0""123456789abcdef1"
uuid="0f1e2d3c-4b5a-4968-8776-""$acct"

repo="$work/repo"
mkdir -p "$repo/hack" "$repo/run"
git -C "$repo" init -q
printf '# header\n' >"$repo/hack/lab-identifiers.allow"
# dq joins its arguments with dots, so the look-alike versions below are assembled at run time like the identifiers.
dq() { local IFS=.; echo "$*"; }
# A file of look-alikes, each of which an earlier draft of the check or a sibling project's scan mistook for an identifier.
cat >"$repo/lookalikes.txt" <<EOF
account key: arn:aws:kms:ap-northeast-2:111122223333:key/$uuid
the AWS docs' example account 123456789012 and instance i-0123456789abcdef0
image sha256:639209c4b3c1f16f${acct}ac889e92db0d4dd4facf5a6987c6d54ef8ac on an account line
nvidia-cudnn-cu12==$(dq 9 1 0 70), a floor of somepkg>=$(dq 1 2 3 4), CUDA_VERSION=$(dq 13 4 3 001) and "version": "$(dq 12 2 0 1)", using Java $(dq 21 0 13 1) with PID 1
a five-part build number $(dq 1 2 3 4 5) and a six-part one $(dq 10 1 22 33 44 55)
the subnet $(dq 172 31 16 0)/20 and the route $(dq 0 0 0 0)/0
the VPC is 10.0.0.0/16, the documentation address is 192.0.2.10, metadata is 169.254.169.254, loopback 127.0.0.1
/home/runner/work and /home/alice/slurm-1.out
the EKS add-on registry 602401143452.dkr.ecr.ap-northeast-2.amazonaws.com
a token count of $acct in a benchmark row
go_gc_heap_allocs_by_size_bytes_bucket{le="6528.$acct"} 47131
{"vllm:kv_cache_usage_perc": 0.$acct, "ttft_buckets": {}}
EOF
commit() { git -C "$repo" add -A && git -C "$repo" -c user.name=t -c user.email=t@example.invalid commit -qm "$1" --allow-empty; }
commit base
# scan: runs the check in the repository and prints its output and status.
scan() { python3 "$check" --root "$repo" 2>&1; echo "rc=$?"; }

out="$(scan)"
[[ "$out" == *"no other file holds an identifier"*"rc=0" ]] && ok "the look-alikes pass, a UUID's twelve-digit tail among them" ||
  bad "look-alikes: $out"

# refused NAME LINE KIND: a new file holding LINE fails, names KIND, and never prints the whole value.
refused() {
  printf '%s\n' "$2" >"$repo/run/new.txt"
  commit "$1"
  out="$(scan)"
  rm -f "$repo/run/new.txt"
  commit "drop $1"
  if [[ "$out" == *"FAIL: run/new.txt holds 1 identifier(s) and is not in hack/lab-identifiers.allow"*"($3)"*"rc=1" ]] &&
    [[ "$out" != *"$4"* ]]; then
    ok "$1 is refused as $3, and the value is not printed"
  else
    bad "$1: $out"
  fi
}
refused "an account in an ARN" "role arn:aws:iam::$acct:role/x" "aws account" "$acct"
refused "an account as a bucket suffix" "s3 cp x s3://gpufault-gpu-$acct/y" "aws account" "$acct"
refused "an account beside the word account" "ACCOUNT_WANT=$acct" "aws account" "$acct"
refused "an account that is a bucket label's whole value" "x_bucket{le=\"$acct\"} 1" "aws account" "$acct"
refused "an account after a point outside a bound" "x_bucket{le=\"1.5\"} 1 account 1.$acct" "aws account" "$acct"
refused "an account shaped like a bound outside a bucket sample" "bucket policy {le=\"1.$acct\"}" "aws account" "$acct"
refused "an account that only begins a bucket label" "x_bucket{le=\"1.$acct-logs\"} 1" "aws account" "$acct"
refused "an account in another field beside the sampler's gauge" "{\"x\": 0.$acct, \"ttft_buckets\": {}}" "aws account" "$acct"
refused "an account that only begins a sampler gauge" "{\"vllm:kv_cache_usage_perc\": 0.$acct-logs, \"ttft_buckets\": {}}" "aws account" "$acct"
refused "an account that is a sampler gauge's whole value" "{\"vllm:kv_cache_usage_perc\": $acct, \"ttft_buckets\": {}}" "aws account" "$acct"
refused "an instance id" "launched $inst" "aws resource id" "$inst"
refused "a subnet id" "subnet-0""a1b2c3d4e5f6a7b8" "aws resource id" "a1b2c3d4e5f6a7b8"
# A hyphen or an underscore joins a resource id to a name, as in node-<instance-id>.log, so it is a boundary like a space.
refused "an instance id after a hyphen" "wrote node-$inst.log" "aws resource id" "$inst"
refused "an instance id after an underscore" "wrote node_$inst.log" "aws resource id" "$inst"
refused "an EC2 host name" "nodeName: ip-10-1-""22-33" "ec2 host name" "22-33"
refused "a private address" "dial tcp 10.1.""22.33:8090" "ipv4 address" "22.33"
refused "a public address" "from 3.35.""200.7" "ipv4 address" "200.7"
# A version pin is the only thing after = that is not an address, so an assignment or a flag value is still read.
refused "an address assigned to a variable" "PRIVATE_IP=10.1.""22.33" "ipv4 address" "22.33"
refused "an address given as a flag's value" "--host=3.35.""200.7" "ipv4 address" "200.7"
# Zero padding alone is not a version, since a fixed-width log column prints a real address that way.
refused "a zero-padded address" "dial tcp 10.001.""022.033:8090" "ipv4 address" "022.033"
# A dot after the fourth number ends a sentence or starts an extension, and only a fifth number makes it something else.
refused "an address ending a sentence" "the node was 10.1.""22.33." "ipv4 address" "22.33"
refused "an address in a file name" "see 10.1.""22.33.log" "ipv4 address" "22.33"
# A hyphen joins a name to an address as often as to a version, so it excuses nothing; versions are excused by their name.
refused "an address after a hyphen" "wrote run-$(dq 10 1 22 33).log" "ipv4 address" "22.33"
# A prefix after a host address is the interface's netmask, as ip addr prints it, so only a network address is excused.
refused "an interface address with its prefix" "inet $(dq 10 1 22 33)/24 scope global eth0" "ipv4 address" "22.33"
# A version name excuses only the numbers on its own line, so an address on the next line is still read.
refused "an address after the word java alone" "the java 10.1.""22.33 host" "ipv4 address" "22.33"
refused "an address on the line after a version name" "CUDA_VERSION="$'\n'"10.1.""22.33" "ipv4 address" "22.33"
refused "a home directory" "/home/""someone/workspace" "home directory" "someone"
# hack/check-evidence-identifiers.sh refuses any SSO role name, so this check and its redactor handle the same names.
sso="AWSReserved""SSO_Admin_0123abcd"
refused "an SSO role name" "assumed-role/$sso/x" "sso role" "$sso"

# The kinds a session log holds beside instances and addresses, each written here in two halves so this file holds none.
refused "a file system id" "volumeHandle: fs-0""a1b2c3d4e5f6a7b8" "aws resource id" "a1b2c3d4e5f6a7b8"
refused "a launch template id" "launch-template/lt-0""a1b2c3d4e5f6a7b8" "aws resource id" "a1b2c3d4e5f6a7b8"
refused "a snapshot id" "from snap-0""a1b2c3d4e5f6a7b8" "aws resource id" "a1b2c3d4e5f6a7b8"
refused "a public DNS name that spells the address" "ssh ubuntu@ec2-3-36-""120-45.ap-northeast-2.compute.amazonaws.com" "ec2 host name" "120-45"
refused "a cluster endpoint" "https://AAAABBBBCCCCDDDD""EEEEFFFF00001111.gr7.ap-northeast-2.eks.amazonaws.com" "eks endpoint" "EEEEFFFF00001111"
refused "a global IPv6 address" "inet6 2406:da12:abc:""de00:1234:5678:9abc:def0/64" "ipv6 address" "9abc:def0"
refused "a shortened global IPv6 address" "peer 2406:da12:""abc::17 port 443" "ipv6 address" "abc::17"
refused "a global IPv6 address that shortens its last group" "peer 2406:1:2:3:4:""5:6:: answered" "ipv6 address" "5:6::"
refused "a global IPv6 address ending a sentence" "the node was 2406:da12:""abc::17." "ipv6 address" "abc::17"
refused "a dual-stack cluster endpoint" "https://AAAABBBBCCCCDDDD""EEEEFFFF00001111.gr7.eks.ap-northeast-2.api.aws" "eks endpoint" "EEEEFFFF00001111"
refused "an access key id that spells a word" "aws_access_key_id = ASIA""FAKEBBBBCCCCDDDD" "access key id" "BBBBCCCCDDDD"
refused "an instance id after a true-colour code" "destroying "$'\x1b'"[38:2:255:0:0m$inst"$'\x1b'"[0m" "aws resource id" "$inst"
refused "an access key id" "aws_access_key_id = ASIA""AAAABBBBCCCCDDDD" "access key id" "BBBBCCCCDDDD"
refused "an e-mail as a session name" "arn:aws:sts::123456789012:assumed-role/role-x/some""one@mail.invalid" "session e-mail" "one@mail.invalid"
# A colour code ends in a letter and a percent escape in a hex digit, and neither is part of the value that follows it.
refused "an instance id after a colour code" "destroying "$'\x1b'"[1m$inst"$'\x1b'"[0m" "aws resource id" "$inst"
refused "an account after a colour code" "aws account "$'\x1b'"[1m$acct"$'\x1b'"[0m" "aws account" "$acct"
refused "an account in a URL-encoded ARN" "arn%3Aaws%3Asts%3A%3A$acct%3Aassumed-role" "aws account" "$acct"
# What must still pass: a clock, a MAC address, the documentation prefix, kind's own network, a link-local address and example keys.
printf '%s\n' "at 12:34:56:789 and 2026:12:23:06 mac 02:42:ac:11:00:02 hash 2a01:3f:77 doc 2001:db8::1 kind fc00:f853:ccd:e793::2 link fe80::1 key AKIAIOSFODNN7EXAMPLE stub ASIAFAKEFAKEFAKEFAKE" >"$repo/run/new.txt"
commit colons
out="$(scan)"
rm -f "$repo/run/new.txt"
commit "drop colons"
[[ "$out" == *"no other file holds an identifier"*"rc=0" ]] && ok "times, MAC addresses, local and documentation addresses and example keys pass" || bad "colon look-alikes: $out"

# The tracked path is published too, so a clean file named after an instance fails.
printf 'clean\n' >"$repo/run/$inst.txt"
commit named-file
out="$(scan)"
[[ "$out" == *"run/<instance-id>.txt holds 1 identifier(s) and is not in"*"(aws resource id)"*"rc=1" && "$out" != *"$inst"* ]] &&
  ok "an identifier in a file's path is found, and the path is printed masked" || bad "path name: $out"
rm -f "$repo/run/$inst.txt"
commit unnamed-file
# Git publishes a symlink's name, so one named after an instance fails whatever it points at.
ln -s lookalikes.txt "$repo/run/$inst"
commit named-link
out="$(scan)"
[[ "$out" == *"run/<instance-id> holds 1 identifier(s)"*"rc=1" ]] && ok "an identifier in a symlink's name is found" || bad "symlink: $out"
rm -f "$repo/run/$inst"
commit unnamed-link
# Git publishes a symlink's target string as its content, so a clean name pointing into someone's home fails.
# The link dangles on purpose: the target is read as text and never opened.
ln -s "/home/""someone/evidence" "$repo/run/latest"
commit target-link
out="$(scan)"
[[ "$out" == *"run/latest holds 1 identifier(s)"*"run/latest:link: /hom"*"(home directory)"*"rc=1" && "$out" != *someone* ]] &&
  ok "an identifier in a symlink's target is found, and not printed" || bad "symlink target: $out"
rm -f "$repo/run/latest"
commit untarget-link
# The allowlist's comments are free text, so an identifier there fails like anywhere else.
printf '# launched %s\n' "$inst" >>"$repo/hack/lab-identifiers.allow"
commit allow-comment
out="$(scan)"
[[ "$out" == *"hack/lab-identifiers.allow holds 1 identifier(s)"*"rc=1" ]] && ok "an identifier in an allowlist comment is found" ||
  bad "allow comment: $out"
printf '# header\n# caller %s\n' "$acct" >"$repo/hack/lab-identifiers.allow"
commit allow-bare
out="$(LAB_ACCOUNT="$acct" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"hack/lab-identifiers.allow holds the lab account 1 time(s)"*"rc=1" ]] &&
  ok "the known lab account in an allowlist comment is found" || bad "allow comment, bare: $out"
printf '# header\n' >"$repo/hack/lab-identifiers.allow"
commit allow-clean

printf 'arn:aws:iam::%s:role/x\n' "$acct" | gzip -n >"$repo/run/rows.jsonl.gz"
commit gz
out="$(scan)"
[[ "$out" == *"run/rows.jsonl.gz holds 1"*"rc=1" ]] && ok "a compressed file is read decompressed" || bad "gzip: $out"
printf 'not gzip' >"$repo/run/rows.jsonl.gz"
commit badgz
out="$(scan)"
[[ "$out" == *"run/rows.jsonl.gz could not be read"*"rc=1" ]] && ok "a compressed file that does not decompress fails" || bad "bad gzip: $out"
rm -f "$repo/run/rows.jsonl.gz"
commit nogz

# A tar is read member by member, since a run's evidence bundle is a tar of logs and its headers made it read as binary.
mkdir -p "$work/bundle/logs"
printf 'role arn:aws:iam::%s:role/x\n' "$acct" >"$work/bundle/logs/session.log"
tar -czf "$repo/run/evidence.tgz" -C "$work/bundle" logs
commit tar
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1"*"run/evidence.tgz:logs/session.log:1: 9999"*"rc=1" ]] &&
  ok "a tar's members are read, and the finding names the member" || bad "tar: $out"
# A bundle cut short loses its gzip trailer, and tarfile alone stopped at the tar's end marker and read it as clean.
mkdir -p "$work/cleanb/logs"
printf 'clean\n' >"$work/cleanb/logs/session.log"
tar -czf "$work/clean.tgz" -C "$work/cleanb" logs
head -c $(($(stat -c %s "$work/clean.tgz") - 8)) "$work/clean.tgz" >"$repo/run/evidence.tgz"
commit truncated
out="$(scan)"
[[ "$out" == *"run/evidence.tgz could not be read"*"rc=1" ]] && ok "a tar whose gzip trailer is cut off fails" || bad "truncated tar: $out"
# A member's name is data too, and a finding prints it masked: here the directory's name, the file's name and its line.
host="ip-10-9-""8-7"
mkdir -p "$work/named/$host"
printf 'role arn:aws:iam::%s:role/x\n' "$acct" >"$work/named/$host/log.txt"
tar -czf "$repo/run/evidence.tgz" -C "$work/named" "$host"
commit named
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 3 identifier(s)"*"ip-<ip>"*"rc=1" && "$out" != *"$host"* ]] &&
  ok "a tar member's name is scanned, and printed with its identifier masked" || bad "member name: $out"
# A tar stores a symlink member's target string, so a member named latest that points into someone's home fails.
mkdir -p "$work/linkb"
ln -s "/""home/""someone/evidence" "$work/linkb/latest"
tar -czf "$repo/run/evidence.tgz" -C "$work/linkb" latest
commit tar-link
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"evidence.tgz:latest:link: /hom"*"(home directory)"*"rc=1" &&
  "$out" != *someone* ]] && ok "a tar member's link target is scanned, and not printed" || bad "tar link: $out"
# A member named after an address with a hyphen before it is found too, since run-<address>.log is how runs name logs.
mkdir -p "$work/hyb"
printf 'clean\n' >"$work/hyb/run-$(dq 10 9 8 7).log"
tar -czf "$repo/run/evidence.tgz" -C "$work/hyb" .
commit tar-hyphen
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"(ipv4 address)"*"rc=1" && "$out" != *"$(dq 10 9 8 7)"* ]] &&
  ok "a tar member named run-<address>.log is found, masked" || bad "tar hyphen: $out"
# A bundle can hold another bundle, such as diag/head.tgz inside a session tar, so archives inside archives are read too.
mkdir -p "$work/nest1/diag"
tar -czf "$work/nest1/diag/head.tgz" -C "$work/bundle" logs
tar -czf "$repo/run/evidence.tgz" -C "$work/nest1" diag
commit nested
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"evidence.tgz:diag/head.tgz!logs/session.log:1: 9999"*"rc=1" ]] &&
  ok "a tar inside a tar is read, and the finding names both" || bad "nested: $out"
# Nesting is read to a bounded depth, and one deeper fails as unchecked rather than passing unread.
mkdir -p "$work/deep"
cp "$work/nest1/diag/head.tgz" "$work/deep/l0.tgz"
for i in 1 2 3; do
  tar -czf "$work/deep/l$i.tgz" -C "$work/deep" "l$((i - 1)).tgz"
done
cp "$work/deep/l3.tgz" "$repo/run/evidence.tgz"
commit deep
out="$(scan)"
[[ "$out" == *"run/evidence.tgz could not be read (NestedArchiveLimit)"*"rc=1" ]] &&
  ok "an archive nested beyond the depth limit fails as unchecked" || bad "deep: $out"
# The same boundary holds in a tar member's name.
mkdir -p "$work/nodeb"
printf 'clean\n' >"$work/nodeb/node-$inst.log"
tar -czf "$repo/run/evidence.tgz" -C "$work/nodeb" "node-$inst.log"
commit tar-node
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"node-<instance-id>.log:name"*"(aws resource id)"*"rc=1" && "$out" != *"$inst"* ]] &&
  ok "a tar member named node-<instance-id>.log is found, masked" || bad "tar node: $out"
# tar drops the leading slash of an absolute path, so a member packed from someone's home is named home/<user>/... .
who="some""one"
mkdir -p "$work/hb/home/$who"
printf 'clean\n' >"$work/hb/home/$who/session.log"
tar -czf "$repo/run/evidence.tgz" -C "$work/hb" "home/$who/session.log"
commit tar-home
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"<home>/session.log:name"*"(home directory)"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "a tar member named home/<user>/... is found, masked" || bad "tar home: $out"
rm -f "$repo/run/evidence.tgz"
# A tracked path is relative too, so a directory named home/<user> in the repository is found the same way.
mkdir -p "$repo/home/$who"
printf 'clean\n' >"$repo/home/$who/notes.txt"
commit tracked-home
out="$(scan)"
[[ "$out" == *"FAIL: <home>/notes.txt holds 1 identifier(s)"*"(home directory)"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "a tracked path under home/<user> is found, masked" || bad "tracked home: $out"
rm -rf "${repo:?}/home"
commit untracked-home
# A link target is a path too, and one without its leading slash, home/<user>/..., is read the same way as a name.
mkdir -p "$work/hl"
ln -s "home/$who/session.log" "$work/hl/latest"
tar -czf "$repo/run/evidence.tgz" -C "$work/hl" latest
commit tar-home-link
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1 identifier(s)"*"latest:link"*"(home directory)"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "a tar link to home/<user>/... is found" || bad "tar home link: $out"
rm -f "$repo/run/evidence.tgz"
ln -s "home/$who/evidence" "$repo/run/latest"
commit tracked-home-link
out="$(scan)"
[[ "$out" == *"run/latest holds 1 identifier(s)"*"(home directory)"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "a tracked symlink to home/<user>/... is found" || bad "tracked home link: $out"
rm -f "$repo/run/latest"
commit untracked-home-link
# The Terraform rule reads the member's own name, so a .tf inside a tar is held to it.
mkdir -p "$work/tf"
printf 'default = ["%s"]\n' "$acct" >"$work/tf/variables.tf"
tar -czf "$repo/run/evidence.tgz" -C "$work/tf" variables.tf
commit tf
out="$(scan)"
[[ "$out" == *"run/evidence.tgz holds 1"*"variables.tf:1: 9999"*"rc=1" ]] && ok "a .tf member is held to the Terraform rule" ||
  bad "tf member: $out"
rm -f "$repo/run/evidence.tgz"
commit notar

# An account with no AWS word nearby, such as saved sts output, is found once the machine knows the account.
printf '%s\n' "$acct" >"$repo/run/caller.txt"
commit bare
out="$(scan)"
[[ "$out" == *"without the lab account"*"rc=0" ]] && ok "without the lab account a bare number passes, and the result says so" ||
  bad "bare, unknown: $out"
out="$(LAB_ACCOUNT="$acct" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"run/caller.txt holds the lab account 1 time(s) with no AWS context"*"rc=1" && "$out" != *"$acct"* ]] &&
  ok "with the lab account in the environment a bare occurrence fails, and is not printed" || bad "bare, env: $out"
# The shell drops a trailing comment from the assignment, so the check must read the same account it does.
printf 'LAB_ACCOUNT=%s  # gpu-lab\n' "$acct" >"$work/lab.env"
out="$(GPUAAS_LAB_ENV="$work/lab.env" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"run/caller.txt holds the lab account"*"rc=1" ]] && ok "the lab file is read when the environment has no account, a trailing comment included" ||
  bad "bare, file: $out"
rm -f "$repo/run/caller.txt"
commit nobare

# hack/check-evidence-identifiers.sh strips NULs and reads what is left, so a log with a NUL in it is read the same way here.
# A log cut short by a crash is padded with NULs, and UTF-16 output has one beside every character.
python3 -c 'import sys; open(sys.argv[1], "wb").write(b"\0" * 64 + b"launched " + sys.argv[2].encode() + b"\n")' "$repo/run/crash.log" "$inst"
python3 -c 'import sys; open(sys.argv[1], "wb").write(("node " + sys.argv[2] + "\n").encode("utf-16-le"))' "$repo/run/wide.log" "$host"
commit nul-logs
out="$(scan)"
[[ "$out" == *"run/crash.log holds 1 identifier(s)"*"rc=1" && "$out" == *"run/wide.log holds 1 identifier(s)"* &&
  "$out" != *"$inst"* && "$out" != *"$host"* ]] && ok "a log with NULs in it is read with them stripped" || bad "nul logs: $out"
rm -f "$repo/run/crash.log" "$repo/run/wide.log"
# A real binary is still skipped, since its bytes are not text with or without the NULs.
python3 -c '
import sys
noise = bytes((i * 151 + 7) % 256 for i in range(6000))
open(sys.argv[1], "wb").write(b"\x7fELF\x02\x01\x01\0" + noise + sys.argv[2].encode() + noise)
' "$repo/run/tool.bin" "$inst"
commit binary
out="$(scan)"
[[ "$out" == *"0 grandfathered file(s)"*"rc=0" ]] && ok "a binary is still skipped" || bad "binary: $out"
rm -f "$repo/run/tool.bin"
commit nul-dropped
# tarfile ends its iteration quietly at a bad header after the first member, so a damaged bundle read as clean.
# Each copy holds a clean member and then one with an identifier; the second header is corrupted, or the tar is cut inside it.
python3 -c '
import gzip, io, sys, tarfile
def tar(members):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.USTAR_FORMAT) as t:
        for name, body in members:
            info = tarfile.TarInfo(name)
            info.size = len(body)
            t.addfile(info, io.BytesIO(body))
    return buf.getvalue()
data = tar([("a.log", b"clean\n" * 100), ("b.log", ("launched " + sys.argv[2] + "\n").encode())])
second = 512 + 1024  # the first header and its 600 bytes of data, padded to whole blocks
corrupt = bytearray(data)
corrupt[second + 148:second + 156] = b"9999999\0"  # a checksum no header has
cut = data[:second + 300]
out = sys.argv[1]
open(out + "/whole.tar", "wb").write(data)
open(out + "/corrupt.tar", "wb").write(bytes(corrupt))
open(out + "/cut.tar", "wb").write(cut)
open(out + "/corrupt.tgz", "wb").write(gzip.compress(bytes(corrupt)))
' "$repo/run" "$inst"
commit damaged-tars
out="$(scan)"
[[ "$out" == *"run/whole.tar holds 1 identifier(s)"* && "$out" == *"run/corrupt.tar could not be read"* &&
  "$out" == *"run/cut.tar could not be read"* && "$out" == *"run/corrupt.tgz could not be read"* && "$out" == *"rc=1" ]] &&
  ok "a tar with a bad or cut header after its first member is reported unread" || bad "damaged tars: $out"
mkdir -p "$work/dt"
cp "$repo/run/corrupt.tar" "$work/dt/"
out="$(python3 "$check" --redact "$work/dt" 2>&1; echo "rc=$?")"
[[ "$out" == *"corrupt.tar could not be checked"*"rc=1" ]] && ok "--redact reports a damaged tar unchecked" || bad "redact damaged tar: $out"
rm -rf "$work/dt" "$repo/run/whole.tar" "$repo/run/corrupt.tar" "$repo/run/cut.tar" "$repo/run/corrupt.tgz"
commit damaged-tars-dropped
# A set account that is not twelve digits is refused, since reading it as unknown would skip the bare-account scan.
# The value is not trimmed into shape and is never printed.
for v in "$acct " " $acct" "${acct}0" "x$acct"; do
  out="$(LAB_ACCOUNT="$v" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
  [[ "$out" == *"LAB_ACCOUNT is set but is not a twelve-digit account"*"rc=2" && "$out" != *"$acct"* ]] ||
    bad "malformed LAB_ACCOUNT '${#v} chars': $out"
done
mkdir -p "$work/empty-red"
out="$(LAB_ACCOUNT="$acct " python3 "$check" --redact "$work/empty-red" 2>&1; echo "rc=$?")"
[[ "$out" == *"LAB_ACCOUNT is set but is not a twelve-digit account"*"rc=2" && "$out" != *"$acct"* && "$out" != *redacted* ]] &&
  ok "a malformed LAB_ACCOUNT is refused by the scan and by --redact, unprinted" || bad "malformed, redact: $out"
printf 'LAB_ACCOUNT=%s1\n' "$acct" >"$work/bad-lab.env"
out="$(env -u LAB_ACCOUNT GPUAAS_LAB_ENV="$work/bad-lab.env" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"LAB_ACCOUNT in the lab file is set but is not a twelve-digit account"*"rc=2" && "$out" != *"$acct"* ]] &&
  ok "a malformed account in the lab file is refused, unprinted" || bad "malformed file: $out"
rm -f "$work/bad-lab.env"
# The allowlist holds exact counts and a digest of the values, so an archive that gains one, or swaps one, fails.
printf 'one %s\n' "$inst" >"$repo/run/old.txt"
commit old
python3 "$check" --root "$repo" --print-allowlist >>"$repo/hack/lab-identifiers.allow"
commit listed
out="$(scan)"
[[ "$out" == *"1 grandfathered file(s)"*"rc=0" ]] && ok "a listed file at its count and values passes" || bad "listed: $out"
# A listed file's bare occurrences are pinned too, so one appended to a grandfathered file fails once the account is known.
# Its own account keeps the look-alikes, one of which embeds $acct in a digest, out of these results.
lab2="9999""66665555"
cp "$repo/hack/lab-identifiers.allow" "$work/allow.saved"
printf 'caller %s\n' "$lab2" >>"$repo/run/old.txt"
commit old-bare
out="$(LAB_ACCOUNT="$lab2" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"run/old.txt holds the lab account 1 time(s) with no AWS context, hack/lab-identifiers.allow allows exactly 0"*"rc=1" &&
  "$out" != *"$lab2"* ]] && ok "a bare occurrence added to a listed file fails" || bad "listed, new bare: $out"
{ printf '# header\n'; LAB_ACCOUNT="$lab2" python3 "$check" --root "$repo" --print-allowlist; } >"$work/allow.new"
cp "$work/allow.new" "$repo/hack/lab-identifiers.allow"
commit old-bare-listed
out="$(LAB_ACCOUNT="$lab2" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"1 grandfathered file(s)"*"rc=0" && "$(cat "$work/allow.new")" != *"$lab2"* ]] &&
  ok "a listed file's bare occurrences pass at their pinned count, and the list holds only the count" || bad "listed, bare pinned: $out"
printf 'again %s\n' "$lab2" >>"$repo/run/old.txt"
commit old-bare-grown
out="$(LAB_ACCOUNT="$lab2" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"run/old.txt holds the lab account 2 time(s) with no AWS context, hack/lab-identifiers.allow allows exactly 1"*"rc=1" ]] &&
  ok "a listed file that gains a bare occurrence beyond its pinned count fails" || bad "listed, bare grown: $out"
# A pinned count describes the account it was taken with, so a machine configured with another account judges from zero.
lab3="9999""55554444"
out="$(LAB_ACCOUNT="$lab3" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"1 grandfathered file(s)"*"rc=0" ]] && ok "a count pinned for one account is not applied to another" ||
  bad "bare, other account: $out"
printf 'third %s\n' "$lab3" >>"$repo/run/old.txt"
commit old-bare-other
out="$(LAB_ACCOUNT="$lab3" python3 "$check" --root "$repo" 2>&1; echo "rc=$?")"
[[ "$out" == *"run/old.txt holds the lab account 1 time(s) with no AWS context, hack/lab-identifiers.allow allows exactly 0"*"rc=1" &&
  "$out" != *"$lab3"* ]] && ok "another account's occurrence in a listed file still fails" || bad "bare, other account added: $out"
printf 'one %s\n' "$inst" >"$repo/run/old.txt"
cp "$work/allow.saved" "$repo/hack/lab-identifiers.allow"
commit old-bare-dropped
# A bare line names a count, not a file to admit, so one for an unlisted path is refused rather than letting the file in.
printf 'bare\tab12\t1\trun/other.txt\n' >>"$repo/hack/lab-identifiers.allow"
commit bare-alone
out="$(scan)"
[[ "$out" == *"run/other.txt has a bare line but no line of its own"*"rc=1" ]] && ok "a bare line for an unlisted file is refused" ||
  bad "bare alone: $out"
cp "$work/allow.saved" "$repo/hack/lab-identifiers.allow"
commit bare-alone-dropped
# A refused allowlist line prints its path, and a path can name a host, so each refusal prints it masked.
# badlist NAME LINES EXPECTED: an allowlist ending in LINES is refused with EXPECTED, and the host is not printed.
badlist() {
  printf '%s' "$2" >>"$repo/hack/lab-identifiers.allow"
  commit "$1"
  out="$(scan)"
  cp "$work/allow.saved" "$repo/hack/lab-identifiers.allow"
  commit "drop $1"
  [[ "$out" == *"$3"*"rc=1" && "$out" != *"$host"* ]] && ok "$1 is refused with its path masked" || bad "$1: $out"
}
badlist "an orphan bare line" "$(printf 'bare\tab12\t1\trun/ip-<ip>.txt#ab12')"$'\n' "run/ip-<ip>.txt#ab12 has a bare line but no line of its own"
badlist "a doubled bare line" "$(printf '1\t0123456789abcdef\trun/ip-<ip>.txt#ab12\nbare\tab12\t1\trun/ip-<ip>.txt#ab12\nbare\tab12\t1\trun/ip-<ip>.txt#ab12')"$'\n' \
  "run/ip-<ip>.txt#ab12 has two bare lines for one account"
badlist "a doubled path line" "$(printf '1\t0123456789abcdef\trun/ip-<ip>.txt#ab12\n1\t0123456789abcdef\trun/ip-<ip>.txt#ab12')"$'\n' \
  "run/ip-<ip>.txt#ab12 is listed twice"
# The allowlist is public, so a line that repeats a path holding an identifier would publish it; such a line is refused.
badlist "a path line holding an identifier" "$(printf '1\t0123456789abcdef\trun/%s.txt' "$host")"$'\n' \
  "hack/lab-identifiers.allow:"
badlist "a bare line holding an identifier" "$(printf '1\t0123456789abcdef\trun/ip-<ip>.txt#ab12\nbare\tab12\t1\trun/%s.txt' "$host")"$'\n' \
  "the path holds an identifier (ec2 host name)"
out="$(printf '1\t0123456789abcdef\trun/%s.txt\n' "$host" >>"$repo/hack/lab-identifiers.allow"; commit raw-path; scan)"
cp "$work/allow.saved" "$repo/hack/lab-identifiers.allow"
commit drop-raw-path
[[ "$out" == *"the path holds an identifier (ec2 host name)"* ]] && ok "the refusal names the kind" || bad "raw path kind: $out"
# A file whose own path holds an identifier is listed by its masked path and a short tag of the real one.
mkdir -p "$repo/run/$inst"
printf 'one %s\n' "$inst" >"$repo/run/$inst/log.txt"
commit keyed
{ printf '# header\n'; python3 "$check" --root "$repo" --print-allowlist; } >"$work/allow.keyed"
cp "$work/allow.keyed" "$repo/hack/lab-identifiers.allow"
commit keyed-listed
out="$(scan)"
[[ "$out" == *"2 grandfathered file(s)"*"rc=0" && "$(cat "$work/allow.keyed")" != *"$inst"* &&
  "$(cat "$work/allow.keyed")" =~ run/\<instance-id\>/log\.txt#[0-9a-f]{4} ]] &&
  ok "a file whose path holds an identifier is listed by a key that does not repeat it" || bad "keyed: $out / $(cat "$work/allow.keyed")"
printf 'two %s\n' "$inst" >>"$repo/run/$inst/log.txt"
commit keyed-grown
out="$(scan)"
[[ "$out" == *"run/<instance-id>/log.txt holds 3 identifier(s), hack/lab-identifiers.allow allows exactly 2"*"rc=1" && "$out" != *"$inst"* ]] &&
  ok "a keyed file that gains one fails" || bad "keyed grown: $out"
# A run directory can be named after the bare account, which only a machine that knows the account can see.
# The key masks every twelve-digit number, so it is the same with the account known or not, and never holds the account.
mkdir -p "$repo/run/$acct"
printf 'one %s\n' "$inst" >"$repo/run/$acct/log.txt"
commit acct-dir
known="$(LAB_ACCOUNT="$acct" python3 "$check" --root "$repo" --print-allowlist 2>&1)"
unknown="$(env -u LAB_ACCOUNT GPUAAS_LAB_ENV=/nonexistent python3 "$check" --root "$repo" --print-allowlist 2>/dev/null)"
[[ "$known" != *"$acct"* && "$unknown" != *"$acct"* && "$(grep -v '^bare' <<<"$known")" == "$unknown" ]] &&
  ok "a path holding the bare account is keyed alike with the account known or not" || bad "acct dir key: $known / $unknown"
rm -rf "${repo:?}/run/$acct"
commit acct-dir-dropped
badlist "a path line holding a twelve-digit number" "$(printf '1\t0123456789abcdef\trun/%s/log.txt' "$acct")"$'\n' \
  "the path holds an identifier (twelve-digit number)"
# Two paths that mask alike and share a tag cannot be told apart by their key, so the check refuses rather than pool them.
twin="$(python3 -c '
import hashlib, sys
want = hashlib.sha256(("check-lab-identifiers path:run/" + sys.argv[1] + "/log.txt").encode()).hexdigest()[:4]
n = 0
while True:
    cand = "i-0" + format(n, "016x")
    if cand != sys.argv[1] and hashlib.sha256(("check-lab-identifiers path:run/" + cand + "/log.txt").encode()).hexdigest()[:4] == want:
        print(cand)
        break
    n += 1
' "$inst")"
mkdir -p "$repo/run/$twin"
printf 'one %s\n' "$inst" >"$repo/run/$twin/log.txt"
commit keyed-twin
out="$(scan)"
[[ "$out" == *"share the key run/<instance-id>/log.txt#"*"rc=1" && "$out" != *"$inst"* && "$out" != *"$twin"* ]] &&
  ok "two files sharing one key are refused" || bad "keyed twin: $out"
rm -rf "${repo:?}/run/$inst" "${repo:?}/run/$twin"
cp "$work/allow.saved" "$repo/hack/lab-identifiers.allow"
commit keyed-dropped
printf 'two %s\n' "$inst" >>"$repo/run/old.txt"
commit grown
out="$(scan)"
[[ "$out" == *"run/old.txt holds 2 identifier(s), hack/lab-identifiers.allow allows exactly 1"*"rc=1" ]] &&
  ok "a listed file that gains one fails" || bad "grown: $out"
printf 'one %s\n' "i-0""fedcba9876543210" >"$repo/run/old.txt"
commit swapped
out="$(scan)"
[[ "$out" == *"run/old.txt holds its listed 1 identifier(s), but not the values"*"rc=1" ]] &&
  ok "a listed file that swaps one value for another fails" || bad "swapped: $out"
printf 'clean\n' >"$repo/run/old.txt"
commit cleaned
out="$(scan)"
[[ "$out" == *"run/old.txt is listed with 1 but holds none"*"rc=1" ]] && ok "a stale line fails, so the list only shrinks on purpose" ||
  bad "stale: $out"

# --redact replaces the newer kinds too, and leaves a colour code where it was.
red2="$work/red2"
mkdir -p "$red2"
printf '%s\n' "fs-0""a1b2c3d4e5f6a7b8 ec2-3-36-""120-45.compute AAAABBBBCCCCDDDD""EEEEFFFF00001111.gr7.ap-northeast-2.eks.amazonaws.com 2406:da12:abc:""de00:1234:5678:9abc:def0 ASIA""AAAABBBBCCCCDDDD assumed-role/r/some""one@mail.invalid "$'\x1b'"[1m$inst"$'\x1b'"[0m" >"$red2/log.txt"
out="$(LAB_ACCOUNT="$acct" python3 "$check" --redact "$red2" 2>&1)"
body="$(cat "$red2/log.txt")"
if [[ "$out" == "redacted under "*"/red2: 1 access key id, 2 aws resource id, 1 ec2 host name, 1 eks endpoint, 1 ipv6 address, 1 session e-mail" ]] &&
  [[ "$body" == "<resource-id> ec2-<ip>.compute <eks-endpoint> <ipv6> <access-key-id> assumed-role/r/<session-name> "$'\x1b'"[1m<instance-id>"$'\x1b'"[0m" ]]; then
  ok "--redact replaces a file system id, a public DNS name, a cluster endpoint, an IPv6 address, a key id, a session e-mail and a coloured instance id"
else
  bad "redact of the newer kinds: $out / $(cat -v <<<"$body")"
fi

# --redact replaces what the scan finds, and a scan of the result finds nothing.
red="$work/red"
mkdir -p "$red/cell"
printf 'arn:aws:iam::%s:role/x %s ip-10-1-2-%s 10.1.2.%s /%s/someone/x\nbare %s\n' "$acct" "$inst" 3 3 home "$acct" >"$red/cell/log.txt"
printf 'subnet-%s\n' "0a1b2c3d4e5f6a7b8" | gzip -n >"$red/cell/rows.gz"
out="$(LAB_ACCOUNT="$acct" python3 "$check" --redact "$red" 2>&1)"
body="$(cat "$red/cell/log.txt"; gzip -dc "$red/cell/rows.gz")"
if [[ "$out" == "redacted under "*"/red: 2 aws account, 2 aws resource id, 1 ec2 host name, 1 home directory, 1 ipv4 address" ]] &&
  [[ "$body" == "arn:aws:iam::<lab-account>:role/x <instance-id> ip-<ip> <ip> <home>/x"*"bare <lab-account>"*"<vpc-id>" ]]; then
  ok "--redact replaces each kind with its placeholder, the bare lab account included, and prints counts only"
else
  bad "redact: $out / $body"
fi
# A log is not always UTF-8, and a redaction rewrites the file, so every byte it does not replace must come back unchanged.
mkdir -p "$red/bytes"
printf 'latin1 \xe9\xff role arn:aws:iam::%s:role/x\n' "$acct" >"$red/bytes/log.txt"
LAB_ACCOUNT="$acct" python3 "$check" --redact "$red" >/dev/null 2>&1
got="$(od -An -c "$red/bytes/log.txt" | tr -s ' \n' ' ')"
want="$(printf 'latin1 \xe9\xff role arn:aws:iam::<lab-account>:role/x\n' | od -An -c | tr -s ' \n' ' ')"
[[ "$got" == "$want" ]] && ok "--redact keeps the bytes it cannot decode and replaces only the identifier" ||
  bad "redact bytes: got [$got] want [$want]"
rm -rf "${red:?}/bytes"
# The evidence check excuses no account, so --redact replaces the public and example ones the scan lets through.
mkdir -p "$red/pub"
pub="6024""01143452"
ex="1111""22223333"
printf 'image %s.dkr.ecr.ap-northeast-2.amazonaws.com/eks/pause\n{"Account": "%s"}\ncp s3://logs-%s/x\n' "$pub" "$ex" "$ex" >"$red/pub/run.log"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
body="$(cat "$red/pub/run.log")"
[[ "$out" == *"3 aws account"*"rc=0" && "$body" != *"$pub"* && "$body" != *"$ex"* &&
  "$body" == *"<lab-account>.dkr.ecr."*'"Account": "<lab-account>"'*"s3://logs-<lab-account>/x" ]] &&
  ok "--redact replaces the accounts the evidence check refuses, public and example ones included" || bad "redact public account: $out / $body"
rm -rf "${red:?}/pub"
# --redact reads a NUL-padded log the same way, so the evidence check finds nothing in it afterwards.
mkdir -p "$red/nul"
python3 -c 'import sys; open(sys.argv[1], "wb").write(b"\0" * 64 + b"launched " + sys.argv[2].encode() + b"\n")' "$red/nul/crash.log" "$inst"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"1 aws resource id"*"rc=0" ]] && ! tr -d '\0' <"$red/nul/crash.log" | grep -qF "$inst" &&
  ok "--redact replaces an identifier in a NUL-padded log" || bad "redact nul: $out"
rm -rf "${red:?}/nul"
# hack/check-evidence-identifiers.sh refuses every home path, so --redact replaces even the generic ones the scan lets through.
mkdir -p "$red/gen"
printf 'ran /%s/%s/x and /%s/%s/y\n' home ubuntu home runner >"$red/gen/run.log"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
body="$(cat "$red/gen/run.log")"
[[ "$out" == *"2 home directory"*"rc=0" && "$body" == "ran <home>/x and <home>/y" ]] &&
  ok "--redact replaces a generic home path as the evidence check refuses it" || bad "redact generic home: $out / $body"
rm -rf "${red:?}/gen"
# The evidence check also refuses a home path whose slash follows a letter or a digit, which the whole-tree scan lets through.
# Its own pattern is read out of it, so the two cannot drift apart unseen.
# Mutations that turn these red: drop EVIDENCE_HOME from redact_text, or from redact_tree's look into a tar.
home_re="$(sed -n 's/^\t"home directory|\(.*\)"$/\1/p' "$(dirname "$check")/check-evidence-identifiers.sh")"
mkdir -p "$red/mnt"
printf 'saved /mnt/%s/alice/work and /var%s/%s/x\n' home /Users "$who" >"$red/mnt/run.log"
before="$(grep -cE "$home_re" "$red/mnt/run.log")"
printf 'saved /mnt/%s/%s/work\n' home "$who" >"$repo/run/mnt.log"
commit mounted-home
scanned="$(scan)"
rm -f "$repo/run/mnt.log"
commit mounted-home-dropped
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
body="$(cat "$red/mnt/run.log")"
[[ -n "$home_re" && "$before" == 1 && "$out" == *"2 home directory"*"rc=0" && "$body" == "saved /mnt<home>/work and /var<home>/x" ]] &&
  ! grep -qE "$home_re" "$red/mnt/run.log" &&
  ok "--redact replaces a home path under another directory as the evidence check refuses it" || bad "redact mounted home: $before / $out / $body"
[[ "$scanned" == *"rc="* && "$scanned" != *mnt.log* ]] && ok "the whole-tree scan still lets a home path under another directory through" || bad "scan mounted home: $scanned"
rm -rf "${red:?}/mnt"
# A tar is not rewritten, so one whose member holds such a path is reported and the redaction does not succeed.
mkdir -p "$red/mntar" "$work/mntar"
printf 'saved /mnt/%s/alice/work\n' home >"$work/mntar/run.log"
tar -czf "$red/mntar/evidence.tgz" -C "$work/mntar" run.log
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"evidence.tgz"*"rc=1" ]] && ok "--redact reports a tar whose member holds such a home path" || bad "redact mounted home in a tar: $out"
rm -rf "${red:?}/mntar"
# A teardown log holds the assumed-role ARN, whose role name the evidence check refuses, so --redact replaces it too.
mkdir -p "$red/sso"
printf 'caller arn:aws:sts::%s:assumed-role/%s/x\n' "$acct" "$sso" >"$red/sso/tagged-before-destroy.txt"
out="$(LAB_ACCOUNT="$acct" python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
body="$(cat "$red/sso/tagged-before-destroy.txt")"
[[ "$out" == *"1 aws account"*"1 sso role"*"rc=0" && "$body" == "caller arn:aws:sts::<lab-account>:assumed-role/<sso-role>/x" ]] &&
  ok "--redact replaces an SSO role name as well as the account" || bad "redact sso: $out / $body"
rm -rf "${red:?}/sso"
# A name is not rewritten, since a scorer may read it, so one that holds an identifier fails the redaction.
mkdir -p "$red/$host"
printf 'clean\n' >"$red/$host/log.txt"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"ip-<ip>/log.txt has an identifier in its name"*"rc=1" && "$out" != *"$host"* ]] &&
  ok "--redact reports a name that holds an identifier, masked" || bad "redact name: $out"
rm -rf "${red:?}/$host"
mkdir -p "$red/empty-$host"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"empty-ip-<ip> has an identifier in its name"*"rc=1" ]] && ok "--redact reports an empty directory's name" ||
  bad "redact dir: $out"
rmdir "$red/empty-$host"
# A symlink is not rewritten either, so one whose target holds an identifier fails the redaction, a directory link included.
ln -s "/home/""someone/x" "$red/cell/latest"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"cell/latest is a symlink whose target holds an identifier"*"rc=1" && "$out" != *someone* ]] &&
  ok "--redact reports a symlink whose target holds an identifier" || bad "redact link: $out"
rm -f "$red/cell/latest"
mkdir -p "$work/run-$host" && ln -s "$work/run-$host" "$red/dirlink"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"dirlink is a symlink whose target holds an identifier"*"rc=1" && "$out" != *"$host"* ]] &&
  ok "--redact reports a directory symlink whose target holds an identifier" || bad "redact dir link: $out"
rm -f "$red/dirlink"
# A file named run-<address>.log is reported by --redact, which does not rename it.
printf 'clean\n' >"$red/run-$(dq 10 9 8 7).log"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"run-<ip>.log has an identifier in its name"*"rc=1" && "$out" != *"$(dq 10 9 8 7)"* ]] &&
  ok "--redact reports a file named run-<address>.log" || bad "redact hyphen: $out"
rm -f "$red/run-$(dq 10 9 8 7).log"
# A tar whose identifier sits in a tar inside it is refused too, and one nested too deep to check is reported as unchecked.
tar -czf "$red/nested.tgz" -C "$work/nest1" diag/head.tgz
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"nested.tgz is a tar that holds identifiers"*"rc=1" ]] && ok "--redact refuses a tar holding a tar with identifiers" ||
  bad "redact nested: $out"
rm -f "$red/nested.tgz"
cp "$work/deep/l3.tgz" "$red/deep.tgz"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"deep.tgz could not be checked (NestedArchiveLimit)"*"rc=1" ]] && ok "--redact reports a tar nested too deep to check" ||
  bad "redact deep: $out"
rm -f "$red/deep.tgz"
# A run tree copied from an absolute path keeps home/<user> as a relative directory, which --redact reports, masked.
mkdir -p "$red/home/$who"
printf 'clean\n' >"$red/home/$who/x.log"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"<home>/x.log has an identifier in its name"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "--redact reports a relative home/<user> path, masked" || bad "redact home: $out"
rm -rf "${red:?}/home"
ln -s "home/$who/x" "$red/latest"
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"latest is a symlink whose target holds an identifier"*"rc=1" && "$out" != *"$who"* ]] &&
  ok "--redact reports a symlink to home/<user>/..." || bad "redact home link: $out"
rm -f "$red/latest"
# The same holds for a tar whose only identifier is a link member's target.
tar -czf "$red/linkbundle.tgz" -C "$work/linkb" latest
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"linkbundle.tgz is a tar that holds identifiers"*"rc=1" && "$out" != *someone* ]] &&
  ok "--redact refuses a tar whose link member points into a home" || bad "redact tar link: $out"
rm -f "$red/linkbundle.tgz"
# A tar is not rewritten in place, so one that holds identifiers fails the redaction rather than passing as done.
tar -czf "$red/bundle.tgz" -C "$work/bundle" logs
out="$(python3 "$check" --redact "$red" 2>&1; echo "rc=$?")"
[[ "$out" == *"bundle.tgz is a tar that holds identifiers"*"rc=1" ]] && ok "--redact refuses a tar that holds identifiers" ||
  bad "redact tar: $out"

# The directory's own path is printed too, and a caller's log of it is archived, so it is masked like any other name.
hostdir="$work/run-$host"
mkdir -p "$hostdir"
printf 'clean\n' >"$hostdir/log.txt"
out="$(python3 "$check" --redact "$hostdir" 2>&1; echo "rc=$?")"
[[ "$out" == "redacted under "*"/run-ip-<ip>: nothing"*"rc=0" && "$out" != *"$host"* ]] &&
  ok "--redact prints the directory it redacted masked" || bad "redact top: $out"
out="$(python3 "$check" --redact "$work/gone-$host" 2>&1; echo "rc=$?")"
[[ "$out" == *"/gone-ip-<ip> is not a directory"*"rc=2" && "$out" != *"$host"* ]] &&
  ok "--redact names a missing directory masked" || bad "redact missing: $out"
out="$(bash -c '. hack/lib/redact-identifiers.sh && redact_identifiers "$1"' _ "$work/gone-$host" 2>&1; echo "rc=$?")"
[[ "$out" == *"/gone-ip-<ip> is not a directory"*"rc=2" && "$out" != *"$host"* ]] &&
  ok "the shell wrapper names a missing directory masked too" || bad "wrapper missing: $out"

if ((fails)); then
  echo "check-lab-identifiers self-test: $fails check(s) failed"
  exit 1
fi
echo "check-lab-identifiers self-test: all checks passed"
