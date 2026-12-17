#!/usr/bin/env python3
"""Refuse a tracked file that would publish the lab's identifiers.

    hack/check-lab-identifiers.py                    # scan every tracked file against the allowlist
    hack/check-lab-identifiers.py --root DIR         # scan the tracked files of another checkout
    hack/check-lab-identifiers.py --print-allowlist  # print what an allowlist matching the tree would hold
    hack/check-lab-identifiers.py --redact DIR       # replace them in a run's directory before it is archived

The repository is public, and on 2026-12-17 the lab account number was found in 475 tracked files.
hack/check-evidence-identifiers.sh reads only files a change adds inside an evidence archive.
Scripts, Terraform defaults and design notes sat outside it, and that is where the number was typed by hand.
So this reads every tracked file, compressed rows included, and compares each file's count with
hack/lab-identifiers.allow.
The allowlist holds the archives committed before this check existed.
They carry checksums that hack/verify-published-evidence.sh pins, so rewriting them would break the evidence.
A file absent from the list must hold no identifier, and a listed file must hold exactly its listed count.
The count is exact rather than a ceiling, so an archive that gains one identifier while losing another still fails.

A finding prints the path, the line and the first four characters of the value, never the value itself.
"""

import argparse
import bisect
import gzip
import lzma
import multiprocessing
import os
import re
import subprocess
import sys

ALLOWLIST = "hack/lab-identifiers.allow"

# AWS documents these account numbers as examples, and the tests' stub accounts use them.
FAKE_ACCOUNTS = {"123456789012", "111122223333", "444455556666", "000000000000"}

# AWS publishes these accounts' registries for everyone: the EKS add-on images and the Deep Learning Containers.
PUBLIC_ACCOUNTS = {"602401143452", "763104351884"}

# AWS documents this instance id as an example.
FAKE_RESOURCE_SUFFIXES = {"0123456789abcdef0", "1234567890abcdef0", "01234567"}

# A twelve-digit run counts as an account only on a line that speaks of AWS, or as the suffix of a resource name.
# Without this a nanosecond timestamp or a token count would read as an account.
# Buckets are named <purpose>-<account> by AWS convention, and this repository's buckets follow it.
ACCOUNT_CONTEXT = re.compile(r"arn:aws|amazonaws\.com|account|tfstate|dkr\.ecr|s3://|bucket|\baws\b", re.IGNORECASE)
# A run inside a longer word is part of a digest or a hash, so letters on either side end the match.
TWELVE_DIGITS = re.compile(r"(?<![0-9A-Za-z])[0-9]{12}(?![0-9A-Za-z])")
NAME_SUFFIX = re.compile(r"[a-z][a-z0-9]*-$")
# A Terraform file has no other use for a twelve-digit literal.
TERRAFORM_SUFFIXES = (".tf", ".tfvars", ".hcl")
# A UUID's last group is twelve hex characters and is often all digits.
# A sibling project found that every twelve-digit match its scan made was such a tail.
UUID_HEAD = re.compile(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-$")

RESOURCE_ID = re.compile(
    r"(?<![A-Za-z0-9_-])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce)-([0-9a-f]{17}|[0-9a-f]{8})(?![0-9a-zA-Z])"
)
EC2_HOST = re.compile(r"(?<![A-Za-z0-9])ip-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}(?![0-9])")
# A version pin such as ==9.1.0.70 has four dotted numbers too, so one after = or - is not read as an address.
IPV4 = re.compile(r"(?<![0-9A-Za-z.=-])([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})(?![0-9.])(/[0-9]{1,2})?")
HOME = re.compile(r"(?<![A-Za-z0-9_.~-])/(home|Users)/([A-Za-z0-9._-]+)")
# A CI runner's home, a documentation placeholder and the slurm lab's made-up users name no person.
GENERIC_HOMES = {"runner", "user", "ubuntu", "ec2-user", "USER", "you", "me", "example", "nonroot", "username", "alice", "bob"}


def ipv4_names_a_host(m):
    octets = [int(m.group(i)) for i in range(1, 5)]
    if any(o > 255 for o in octets):
        return False
    a, b, c, _ = octets
    prefix = m.group(5)
    # A CIDR shorter than /32 is a range a configuration chooses, not a machine that existed.
    if prefix and int(prefix[1:]) < 32:
        return False
    if a in (0, 127) or a >= 224:
        return False
    # Link-local holds the instance metadata address every EC2 script uses.
    if a == 169 and b == 254:
        return False
    # RFC 5737 reserves these three ranges for documentation, so the tests' fake addresses use them.
    if (a, b, c) in ((192, 0, 2), (198, 51, 100), (203, 0, 113)):
        return False
    return True


# The context is read from a window around the match rather than its whole line.
# A row of JSON can be megabytes on one line, and searching it once per match made the scan quadratic.
WINDOW = 160


def window_around(text, pos):
    start = max(text.rfind("\n", max(0, pos - WINDOW), pos) + 1, pos - WINDOW)
    end = text.find("\n", pos, pos + WINDOW)
    return text[start : end if end >= 0 else pos + WINDOW], pos - start


def account_hits(text, path):
    terraform = path.endswith(TERRAFORM_SUFFIXES)
    for m in TWELVE_DIGITS.finditer(text):
        if m.group(0) in FAKE_ACCOUNTS or m.group(0) in PUBLIC_ACCOUNTS:
            continue
        around, col = window_around(text, m.start())
        before = around[:col]
        if UUID_HEAD.search(before[-40:]):
            continue
        if terraform or NAME_SUFFIX.search(before[-40:]) or ACCOUNT_CONTEXT.search(around):
            yield m.start(), m.group(0)


def resource_hits(text, path):
    for m in RESOURCE_ID.finditer(text):
        if m.group(2) not in FAKE_RESOURCE_SUFFIXES:
            yield m.start(), m.group(0)


def ec2_host_hits(text, path):
    for m in EC2_HOST.finditer(text):
        yield m.start(), m.group(0)


def ipv4_hits(text, path):
    for m in IPV4.finditer(text):
        if ipv4_names_a_host(m):
            yield m.start(), m.group(0)


def home_hits(text, path):
    for m in HOME.finditer(text):
        if m.group(2) not in GENERIC_HOMES:
            yield m.start(), m.group(0)


# What --redact puts in place of each kind.
# A resource id other than an instance's is a network one in every archive so far, so it shares <vpc-id>.
PLACEHOLDERS = {
    "aws account": "<lab-account>",
    "ec2 host name": "ip-<ip>",
    "ipv4 address": "<ip>",
    "home directory": "<home>",
}


def placeholder(kind, value):
    if kind == "aws resource id":
        return "<instance-id>" if value.startswith("i-") else "<vpc-id>"
    return PLACEHOLDERS[kind]


KINDS = (
    ("aws account", account_hits),
    ("aws resource id", resource_hits),
    ("ec2 host name", ec2_host_hits),
    ("ipv4 address", ipv4_hits),
    ("home directory", home_hits),
)


def read_text(path):
    """Return the file's text, or None for a file that is not text."""
    with open(path, "rb") as f:
        data = f.read()
    # Compressed rows are what an archive keeps its identifiers in, so they are read decompressed.
    # One that does not decompress raises, because reading it as empty would pass every kind.
    if path.endswith(".gz"):
        data = gzip.decompress(data)
    elif path.endswith(".xz"):
        data = lzma.decompress(data)
    if b"\0" in data[:8192]:
        return None
    return data.decode("utf-8", errors="replace")


def scan(path):
    """Yield (line number, kind, value) for each identifier in one file."""
    text = read_text(path)
    if text is None:
        return
    # The patterns run over the whole text, because a per-line loop took 90 s over this repository's rows.
    newlines = None
    for name, hits in KINDS:
        for pos, value in hits(text, path):
            if newlines is None:
                newlines = [i for i, ch in enumerate(text) if ch == "\n"]
            yield bisect.bisect_left(newlines, pos) + 1, name, value


def scan_one(item):
    p, full = item
    try:
        return p, list(scan(full)), None
    except (OSError, EOFError, gzip.BadGzipFile, lzma.LZMAError) as e:
        return p, None, type(e).__name__


def redact_text(text, path):
    """Return the text with every identifier replaced, and the number replaced per kind."""
    spans = []
    for name, hits in KINDS:
        for pos, value in hits(text, path):
            spans.append((pos, pos + len(value), placeholder(name, value), name))
    # The lab account is also replaced where no context marks it, since a runner knows the exact value it must hide.
    lab = os.environ.get("LAB_ACCOUNT", "")
    if re.fullmatch(r"[0-9]{12}", lab):
        for m in re.finditer(r"(?<![0-9])" + lab + r"(?![0-9])", text):
            spans.append((m.start(), m.end(), "<lab-account>", "aws account"))
    spans.sort()
    out, last, counts = [], 0, {}
    for start, end, repl, name in spans:
        # Two kinds never claim the same characters in practice, and if they did the first one wins.
        if start < last:
            continue
        out.append(text[last:start])
        out.append(repl)
        last = end
        counts[name] = counts.get(name, 0) + 1
    out.append(text[last:])
    return "".join(out), counts


def redact_tree(top):
    """Rewrite every text file under top in place, compressed ones included, and return the counts per kind."""
    total = {}
    for root, _, files in os.walk(top):
        for name in sorted(files):
            path = os.path.join(root, name)
            if os.path.islink(path):
                continue
            text = read_text(path)
            if text is None:
                continue
            new, counts = redact_text(text, path)
            if not counts:
                continue
            data = new.encode("utf-8")
            if path.endswith(".gz"):
                data = gzip.compress(data, mtime=0)
            elif path.endswith(".xz"):
                data = lzma.compress(data)
            with open(path, "wb") as f:
                f.write(data)
            for k, n in counts.items():
                total[k] = total.get(k, 0) + n
    return total


def tracked(root):
    out = subprocess.run(["git", "-C", root, "ls-files", "-z"], check=True, capture_output=True).stdout
    return [p for p in out.decode().split("\0") if p]


def load_allowlist(root):
    allowed = {}
    with open(os.path.join(root, ALLOWLIST), encoding="utf-8") as f:
        for n, raw in enumerate(f, 1):
            line = raw.rstrip("\n")
            if not line or line.startswith("#"):
                continue
            count, sep, path = line.partition("\t")
            if not sep or not count.isdigit() or int(count) < 1:
                raise SystemExit(f"{ALLOWLIST}:{n}: expected '<count><TAB><path>' with a count of at least 1")
            if path in allowed:
                raise SystemExit(f"{ALLOWLIST}:{n}: {path} is listed twice")
            allowed[path] = int(count)
    return allowed


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", default=".")
    ap.add_argument("--print-allowlist", action="store_true")
    ap.add_argument("--redact", metavar="DIR", help="replace every identifier in the files under DIR, in place")
    args = ap.parse_args()

    if args.redact:
        if not os.path.isdir(args.redact):
            print(f"check-lab-identifiers: {args.redact} is not a directory", file=sys.stderr)
            return 2
        total = redact_tree(args.redact)
        # The counts are printed so a caller can record what was replaced, and the values are not, for the same reason.
        summary = ", ".join(f"{n} {k}" for k, n in sorted(total.items())) or "nothing"
        print(f"redacted under {args.redact}: {summary}")
        return 0
    root = args.root

    paths = []
    for p in tracked(root):
        full = os.path.join(root, p)
        # A tracked symlink or a file deleted in the working tree has nothing of its own to read.
        if not os.path.islink(full) and os.path.isfile(full):
            paths.append((p, full))

    counts = {}
    first = {}
    unreadable = []
    # The rows run to about half a gigabyte, and one process took 95 s over them, so the files are spread over the cores.
    with multiprocessing.Pool() as pool:
        for p, hits, error in pool.imap_unordered(scan_one, paths, chunksize=16):
            if error:
                unreadable.append((p, error))
            elif hits:
                counts[p] = len(hits)
                first[p] = hits

    if args.print_allowlist:
        for p in sorted(counts):
            print(f"{counts[p]}\t{p}")
        return 0

    allowed = load_allowlist(root)
    failures = 0
    for p, e in unreadable:
        print(f"FAIL: {p} could not be read ({e}), so its content was not checked")
        failures += 1
    for p in sorted(set(counts) | set(allowed)):
        have, want = counts.get(p, 0), allowed.get(p, 0)
        if have == want:
            continue
        failures += 1
        if want == 0:
            print(f"FAIL: {p} holds {have} identifier(s) and is not in {ALLOWLIST}")
        elif have == 0:
            print(f"FAIL: {p} is listed with {want} but holds none (remove its line from {ALLOWLIST})")
        else:
            print(f"FAIL: {p} holds {have} identifier(s), {ALLOWLIST} allows exactly {want}")
        for n, name, value in first.get(p, [])[:3]:
            print(f"  {p}:{n}: {value[:4]}… ({name})")

    if failures:
        print(f"check-lab-identifiers: {failures} finding(s)", file=sys.stderr)
        print(
            "Read the value from the environment or hack/lib/lab-env.sh, or replace it with a placeholder "
            "(<lab-account>, <instance-id>, <ip>, <vpc-id>, <home>); hack/lib/redact-identifiers.sh does this for a run archive.",
            file=sys.stderr,
        )
        return 1
    print(f"check-lab-identifiers: {len(allowed)} grandfathered file(s) at their listed counts, no other file holds an identifier")
    return 0


if __name__ == "__main__":
    sys.exit(main())
