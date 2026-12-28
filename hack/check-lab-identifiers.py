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
The list also pins a digest of each file's values, so an archive that swaps one identifier for another fails too.
Tar members are read one by one, since a run's evidence bundle is a tar of logs.
Member names and each tracked path are read too, since a directory can be named after a host or an instance.
A symlink's target string is read as text and never followed, since git publishes that string as the link's content.
With the lab account known (LAB_ACCOUNT, or the lab file hack/lib/lab-env.sh reads), an unlisted file may not hold it
even with no AWS word nearby, and a listed file must hold it exactly as often as its bare line says.

A finding prints the path, the line and the first four characters of the value, never the value itself.
"""

import argparse
import bisect
import gzip
import hashlib
import io
import ipaddress
import lzma
import multiprocessing
import os
import re
import subprocess
import sys
import tarfile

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
# A Prometheus histogram's upper bound, such as the Go runtime prints for its heap sizes, can have twelve decimals on a _bucket line.
# Only the decimals that end the le label of a line that begins as a _bucket sample are excused, so an account anywhere else still counts.
BUCKET_BOUND = re.compile(r'\A[a-zA-Z_:][a-zA-Z0-9_:]*_bucket\{(?:[^{}]*,)?le="[0-9]+\.\Z')
# The observe study's sampler writes vLLM's KV-cache gauge as a JSON decimal beside a "ttft_buckets" key, and it can have twelve decimals.
# --redact put <lab-account> into 219 such samples of the 2026-12-26 run, and the scorer could no longer read them.
# Only the decimals of that one field are excused, up to the comma or brace that ends the number.
SAMPLE_DECIMAL = re.compile(r'"vllm:kv_cache_usage_perc": [0-9]+\.\Z')
NAME_SUFFIX = re.compile(r"[a-z][a-z0-9]*-$")
# A Terraform file has no other use for a twelve-digit literal.
TERRAFORM_SUFFIXES = (".tf", ".tfvars", ".hcl")
# A UUID's last group is twelve hex characters and is often all digits.
# A sibling project found that every twelve-digit match its scan made was such a tail.
UUID_HEAD = re.compile(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-$")

# A hyphen or an underscore before the id is a boundary, since node-<instance-id>.log is how a log is named after a host.
RESOURCE_ID = re.compile(
    r"(?<![A-Za-z0-9])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce|fs|lt|snap)-([0-9a-f]{17}|[0-9a-f]{8})(?![0-9a-zA-Z])"
)
# The private name spells the private address after ip-, and the public DNS name spells the public one after ec2-.
EC2_HOST = re.compile(r"(?<![A-Za-z0-9])(?:ip|ec2)-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}(?![0-9])")
# A cluster's API endpoint is thirty-two hex characters that name that one cluster for as long as it lives.
# A dual-stack cluster answers under api.aws, with the region after the service name.
EKS_ENDPOINT = re.compile(r"(?<![A-Za-z0-9])[0-9A-Fa-f]{32}(?:\.[a-z0-9-]+){1,4}\.(?:eks\.amazonaws\.com|api\.aws)")
# An access key id is not the secret, and it still names the account and the session it was issued to.
ACCESS_KEY_ID = re.compile(r"(?<![A-Za-z0-9])(?:AKIA|ASIA)[A-Z2-7]{16}(?![A-Za-z0-9])")
# The id AWS documents as an example, and the one this repository's stubs use.
# They are named whole, since every letter of EXAMPLE and FAKE can stand in an id AWS issues.
FAKE_KEY_IDS = {"AKIAIOSFODNN7EXAMPLE", "ASIAFAKEFAKEFAKEFAKE"}
# An SSO session is named after the person, usually by e-mail address, and the ARN of every call carries it.
SESSION_EMAIL = re.compile(r"(?<=assumed-role/)([A-Za-z0-9_+=,.@-]+/)([A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)")
# Only a global address is read, one whose first group begins with 2 or 3.
# A link-local or unique-local one names no machine outside its own network, and kind's own network is unique-local.
# The pattern finds a run of groups and colons, and ipaddress decides whether it is an address at all.
# That refuses a clock time, a MAC address and a digest with colons, none of which has eight groups or a double colon.
IPV6 = re.compile(r"(?<![0-9A-Fa-f:.])[23][0-9A-Fa-f]{3}:[0-9A-Fa-f:]*[0-9A-Fa-f:](?![0-9A-Fa-f])")
# The documentation prefix names no machine.
IPV6_DOCUMENTATION = re.compile(r"2001:0?[Dd][Bb]8(?::|$)")
# A terminal colour code ends in a letter and a percent escape in a hex digit, and both stand directly before a value.
# Every pattern here refuses a match that follows a letter or a digit, so a coloured or URL-encoded identifier passed.
# Each is replaced by spaces of its own length before matching, which keeps every position where it was.
# A true-colour code separates its numbers with colons as often as with semicolons.
ESCAPES = re.compile(r"\x1b\[[0-9;:?]*[A-Za-z]|%[0-9A-Fa-f]{2}")


def blanked(text):
    """Return the text with terminal escapes and percent escapes replaced by spaces of the same length."""
    return ESCAPES.sub(lambda m: " " * len(m.group(0)), text)
# A version pin after == has four dotted numbers too, so one after a version operator is not read as an address.
# A hyphen excuses nothing, because run-<address>.log names a log as often as name-<version> names a package.
# A lone = is left out of that, because PRIVATE_IP=<address> and --host=<address> are how a log records a real address.
# Only a fifth number ends the match, since a dot alone after the fourth closes a sentence or opens a file extension.
IPV4 = re.compile(
    r"(?<![0-9A-Za-z.])(?<![=<>!~]=)([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})(?![0-9]|\.[0-9])(/[0-9]{1,2})?"
)
# hack/check-evidence-identifiers.sh refuses any SSO role name, and a teardown log's assumed-role ARN carries one.
# The redactor masked that ARN's account and left the role, so it reported success on an archive the CI check refused.
# A name must follow the prefix, so code that only names the prefix, as that check and hack/mig-probe/probe.sh do, passes.
SSO_ROLE = re.compile(r"AWSReservedSSO_[A-Za-z0-9][A-Za-z0-9_+=,.@-]*")
# hack/check-evidence-identifiers.sh refuses an account in these places and excuses none, the public and example ones included.
# The whole-tree scan keeps its exemptions, since docs and fixtures name those accounts, but --redact follows the evidence check.
# Its success then means the archive passes that check, which a public EKS add-on image in a pod log used to fail.
# The check reads a file line by line, so no space class here crosses a newline.
EVIDENCE_ACCOUNT = re.compile(
    r"arn:aws:[a-z0-9-]+:[a-z0-9-]*:(?P<a>[0-9]{12}):"
    r"|(?P<b>[0-9]{12})\.dkr\.ecr\."
    r"|\"Account\"[^\S\n]*:[^\S\n]*\"(?P<c>[0-9]{12})\""
    r"|[Aa]ccount[_ -]?(?:[Ii][Dd])?[=: \"]{1,3}(?P<d>[0-9]{12})(?![0-9])"
)
# Its bucket rule matches twelve digits anywhere in an s3:// name, so every such run in the name is replaced.
EVIDENCE_BUCKET = re.compile(r"s3://[A-Za-z0-9.-]*")
EVIDENCE_DIGITS = re.compile(r"[0-9]{12,}")
HOME = re.compile(r"(?<![A-Za-z0-9_.~-])/(home|Users)/([A-Za-z0-9._-]+)")
# The evidence check refuses a home path wherever it stands, one under another directory such as /mnt included.
# The whole-tree scan keeps HOME, since a path of that shape in the code names no one, and --redact follows the evidence check.
EVIDENCE_HOME = re.compile(r"/(?:home|Users)/[A-Za-z0-9._-]+")
# A CI runner's home, a documentation placeholder and the slurm lab's made-up users name no person.
GENERIC_HOMES = {"runner", "user", "ubuntu", "ec2-user", "USER", "you", "me", "example", "nonroot", "username", "alice", "bob"}


# A version such as a CUDA_VERSION assignment or a JSON "version" field is four dotted numbers assigned to a name that says so.
# The exception is tied to that name, since zero padding alone also appears in a fixed-width log column of real addresses.
# Only spaces and tabs may stand between the name and the number, so a version on the line above excuses nothing.
# It ends at \Z rather than $, because $ also matches before a final newline and let VERSION= on the line above through.
# A Spring Boot service's first log line says which runtime it uses, as "using Java" and four dotted numbers, with no assignment.
VERSION_BEFORE = re.compile(r"(?:version[\"']?[ \t]*[:=][ \t]*[\"']?v?|\busing java[ \t])\Z", re.IGNORECASE)


def ipv4_names_a_host(m):
    if VERSION_BEFORE.search(m.string[max(0, m.start() - 40) : m.start()]):
        return False
    octets = [int(m.group(i)) for i in range(1, 5)]
    if any(o > 255 for o in octets):
        return False
    a, b, c, _ = octets
    prefix = m.group(5)
    # A network address with its prefix is a range a configuration chooses, not a machine that existed.
    # A host address with one is an interface, as ip addr prints inet <address>/24, so only zero host bits excuse it.
    if prefix and int(prefix[1:]) < 32:
        bits = 32 - int(prefix[1:])
        address = (a << 24) | (b << 16) | (c << 8) | octets[3]
        if address & ((1 << bits) - 1) == 0:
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
        # A window cut before the line's start excuses nothing, because the sample's name is then not seen.
        if BUCKET_BOUND.search(before) and around[col + 12 : col + 13] == '"' and m.start() - col == text.rfind("\n", 0, m.start()) + 1:
            continue
        if SAMPLE_DECIMAL.search(before) and around[col + 12 : col + 13] in (",", "}"):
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


def sso_role_hits(text, path):
    for m in SSO_ROLE.finditer(text):
        yield m.start(), m.group(0)


def eks_endpoint_hits(text, path):
    for m in EKS_ENDPOINT.finditer(text):
        yield m.start(), m.group(0)


def access_key_hits(text, path):
    for m in ACCESS_KEY_ID.finditer(text):
        if m.group(0) not in FAKE_KEY_IDS:
            yield m.start(), m.group(0)


def session_email_hits(text, path):
    for m in SESSION_EMAIL.finditer(text):
        yield m.start(2), m.group(2)


def ipv6_hits(text, path):
    for m in IPV6.finditer(text):
        value = m.group(0)
        # A colon that ends a clause is not part of the address, and one that closes a double colon is.
        if value.endswith(":") and not value.endswith("::"):
            value = value[:-1]
        try:
            ipaddress.IPv6Address(value)
        except ValueError:
            continue
        if not IPV6_DOCUMENTATION.match(value):
            yield m.start(), value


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
    "sso role": "<sso-role>",
    "eks endpoint": "<eks-endpoint>",
    "access key id": "<access-key-id>",
    "session e-mail": "<session-name>",
    "ipv6 address": "<ipv6>",
}


def placeholder(kind, value):
    if kind == "aws resource id":
        if value.startswith(("fs-", "lt-", "snap-")):
            return "<resource-id>"
        return "<instance-id>" if value.startswith("i-") else "<vpc-id>"
    if kind == "ec2 host name" and value.startswith("ec2-"):
        return "ec2-<ip>"
    return PLACEHOLDERS[kind]


KINDS = (
    ("aws account", account_hits),
    ("aws resource id", resource_hits),
    ("ec2 host name", ec2_host_hits),
    ("ipv4 address", ipv4_hits),
    ("home directory", home_hits),
    ("sso role", sso_role_hits),
    ("eks endpoint", eks_endpoint_hits),
    ("access key id", access_key_hits),
    ("session e-mail", session_email_hits),
    ("ipv6 address", ipv6_hits),
)


TAR_SUFFIXES = (".tar", ".tgz", ".tar.gz", ".tar.xz", ".txz")
# A bundle holds per-host bundles, such as diag/head.tgz, so archives inside archives are read to this many levels.
# A nested archive is read into memory to be opened, so its size is bounded as well.
MAX_NESTED_DEPTH = 2
MAX_NESTED_BYTES = 256 << 20


class NestedArchiveLimit(tarfile.TarError):
    """An archive nested deeper or larger than the bounds, which is reported as unchecked rather than read as clean."""


# A control byte other than these whitespace and terminal ones does not occur in text.
TEXT_CONTROLS = set(b"\t\n\r\f\b\v\x1b")


def decode(data):
    """Return the bytes as text with NULs removed, or None for bytes that are not text."""
    # hack/check-evidence-identifiers.sh strips NULs and reads what is left, so a NUL alone no longer makes a file binary.
    # A log cut short by a crash is padded with NULs, and UTF-16 output has one beside every character; both were skipped.
    # A binary is told apart by what is left: in a sample of text, few bytes are control bytes or invalid UTF-8.
    data = data.replace(b"\0", b"")
    sample = data[:8192]
    if sample:
        controls = sum(1 for c in sample if (c < 0x20 and c not in TEXT_CONTROLS) or c == 0x7F)
        # A character cut at the end of the sample is not counted as invalid.
        invalid = sample[:-3].decode("utf-8", errors="replace").count("\ufffd")
        if controls + invalid > 0.3 * len(sample):
            return None
    # Undecodable bytes become lone surrogates rather than U+FFFD, so --redact can write them back exactly as they were.
    # The NULs are not written back, so a redacted file differs from its original by them as well.
    return data.decode("utf-8", errors="surrogateescape")


def unpack(name, data):
    # Compressed rows are what an archive keeps its identifiers in, so they are read decompressed.
    # One that does not decompress raises, because reading it as empty would pass every kind.
    if name.endswith(".gz"):
        return gzip.decompress(data)
    if name.endswith(".xz"):
        return lzma.decompress(data)
    return data


def read_text(path):
    """Return the file's text, or None for a file that is not text."""
    with open(path, "rb") as f:
        return decode(unpack(path, f.read()))


def rooted(name):
    """The name as an absolute path, so a relative home/<user>/... reads like /home/<user>/... to the home pattern."""
    # tar strips the leading slash when it packs an absolute path, and tracked and --redact paths are relative too.
    # A link target can be written either way, so it is rooted the same before it is read.
    return name if name.startswith("/") else "/" + name


def masked(name):
    """A tar member's name or a path with any identifier in it replaced, so a finding can print it."""
    shown = redact_text(rooted(name), name)[0]
    # The slash added for the check is taken off again unless a placeholder replaced it.
    return shown if name.startswith("/") or not shown.startswith("/") else shown[1:]


class TarEndInvalid(tarfile.ReadError):
    """A tar that stops without its end-of-archive blocks, which is reported as unread rather than read as clean."""


class Recorded:
    """A read-only stream that keeps its last bytes, so the bytes where tarfile stopped can be looked at again."""

    KEEP = 1 << 20

    def __init__(self, raw):
        self.raw, self.tail, self.tail_start = raw, b"", 0

    def read(self, n=-1):
        data = self.raw.read(n)
        self.tail += data
        if len(self.tail) > 2 * self.KEEP:
            self.tail_start += len(self.tail) - self.KEEP
            self.tail = self.tail[-self.KEEP:]
        return data


def tar_stream(name, raw):
    """The decompressed stream of a tar named name, read from the binary file object raw."""
    if name.endswith((".tgz", ".tar.gz")):
        return gzip.GzipFile(fileobj=raw)
    if name.endswith((".txz", ".tar.xz")):
        return lzma.LZMAFile(raw)
    return raw


def tar_texts(raw, prefix, depth):
    """Yield (location, name, text) for each name, link target and text member of the tar streamed from raw."""
    raw = Recorded(raw)
    with tarfile.open(fileobj=raw, mode="r|") as tar:
        for member in tar:
            where = prefix + masked(member.name)
            # A member's name is archive data too, and it can carry a host name or a home directory.
            yield f"{where}:name", member.name, rooted(member.name)
            # A symlink or hard link member stores its target string, which unpacks as written, so it is read too.
            if member.issym() or member.islnk():
                yield f"{where}:link", member.name, rooted(member.linkname)
            if not member.isfile():
                continue
            f = tar.extractfile(member)
            if f is None:
                continue
            if member.name.endswith(TAR_SUFFIXES):
                # An archive inside the bundle read as binary and passed, so it is opened and read like the outer one.
                if depth >= MAX_NESTED_DEPTH or member.size > MAX_NESTED_BYTES:
                    raise NestedArchiveLimit(f"{where} is nested beyond {MAX_NESTED_DEPTH} levels or {MAX_NESTED_BYTES} bytes")
                yield from tar_texts(tar_stream(member.name, io.BytesIO(f.read())), f"{where}!", depth + 1)
                continue
            text = decode(unpack(member.name, f.read()))
            if text is not None:
                yield where, member.name, text
        end = tar.offset
    # tarfile ends its iteration without an error at a corrupted or cut header after the first member.
    # So the tar must end in the two zero blocks that close an archive, followed by nothing but zero padding.
    # A bundle damaged after its first members failed neither way before and read as clean.
    if end < raw.tail_start:
        raise TarEndInvalid(f"{prefix or 'the tar'} stopped where its end could not be read again")
    after = len(raw.tail) - (end - raw.tail_start)
    rest_ok = after >= 0 and not raw.tail[end - raw.tail_start:].strip(b"\0")
    # The stream is read to its end, so a compressed bundle cut short also fails on its missing trailer.
    while chunk := raw.read(1 << 20):
        after += len(chunk)
        rest_ok = rest_ok and not chunk.strip(b"\0")
    if not rest_ok or after < 2 * tarfile.BLOCKSIZE:
        raise TarEndInvalid(f"{prefix or 'the tar'} does not end in the end-of-archive blocks")


def read_texts(path):
    """Yield (location, name, text) for each text a file holds: the file itself, or each regular member of a tar.

    The name is what the path-based rules read, and the location is what a finding prints.
    """
    # A run's evidence bundle is a tar of logs, and its header bytes made the whole bundle read as binary and pass.
    if path.endswith(TAR_SUFFIXES):
        # The tar is streamed member by member, so a large bundle is never held whole in memory.
        with open(path, "rb") as f:
            yield from tar_texts(tar_stream(path, f), "", 0)
        return
    text = read_text(path)
    if text is not None:
        yield None, path, text


def lab_account_source():
    """Return (value, where) for the lab account as configured, unvalidated; where is '' when none is set."""
    lab = os.environ.get("LAB_ACCOUNT", "")
    if lab:
        return lab, "LAB_ACCOUNT"
    f = os.environ.get("GPUAAS_LAB_ENV") or os.path.expanduser("~/.config/gpuaas/lab.env")
    try:
        with open(f, encoding="utf-8") as fh:
            for line in fh:
                k, _, v = line.strip().partition("=")
                if k in ("LAB_ACCOUNT", "export LAB_ACCOUNT"):
                    # The shell that hack/lib/lab-env.sh sources it with drops a trailing comment, so this does too.
                    lab = re.split(r"\s+#", v, maxsplit=1)[0].strip().strip("\"'")
    except OSError:
        pass
    return lab, "LAB_ACCOUNT in the lab file" if lab else ""


def lab_account_error():
    """Return why a configured lab account is refused, or None; the message never holds the value."""
    # A set account that is not twelve digits read as unknown, which skipped the bare-account scan without a word.
    # It is refused as written rather than trimmed, since a secret saved with a stray space is a mistake to fix at its source.
    lab, where = lab_account_source()
    if where and not re.fullmatch(r"[0-9]{12}", lab):
        return f"{where} is set but is not a twelve-digit account; fix it, or unset it to scan without the account"
    return None


def lab_account():
    """The lab account if this machine knows it, from the environment or the lab file, else ''."""
    # Without it an account with no AWS word nearby, such as saved `sts get-caller-identity` output, passes.
    # CI hands it over from the LAB_ACCOUNT_ID secret, and a fork's pull request, which has no secrets, goes without.
    # main refuses a malformed one first, so the '' here only ever means that none is set.
    lab, _ = lab_account_source()
    return lab if re.fullmatch(r"[0-9]{12}", lab) else ""


def text_hits(text, name, lab=""):
    """Return (pos, kind, value) for each identifier in a text, the bare lab account included when it is known."""
    text = blanked(text)
    found = [(pos, kind, value) for kind, hits in KINDS for pos, value in hits(text, name)]
    if lab:
        taken = {pos for pos, _, _ in found}
        found += [(m.start(), "bare lab account", lab) for m in re.finditer(r"(?<![0-9])" + lab + r"(?![0-9])", text)
                  if m.start() not in taken]
    return found


def scan(path, lab=""):
    """Yield (location, kind, value) for each identifier in one file, the location being line or member:line."""
    for where, name, text in read_texts(path):
        # The patterns run over the whole text, because a per-line loop took 90 s over this repository's rows.
        # They are given the member's own name, so a .tf inside a tar is held to the Terraform rule.
        found = text_hits(text, name, lab)
        if not found:
            continue
        if where is not None and where.endswith((":name", ":link")):
            for _, kind, value in found:
                yield where, kind, value
            continue
        newlines = [i for i, ch in enumerate(text) if ch == "\n"]
        for pos, kind, value in found:
            n = bisect.bisect_left(newlines, pos) + 1
            yield (f"{where}:{n}" if where else str(n)), kind, value


def name_hits(name, lab=""):
    """Yield ("name", kind, value) for each identifier in a path, the lab account included when it is known."""
    yield from (("name", kind, value) for _, kind, value in text_hits(rooted(name), name, lab))


def scan_one(item):
    p, full, lab = item
    try:
        # The tracked path is published as well, and a run directory can be named after an instance.
        named = list(name_hits(p, lab))
        if os.path.islink(full):
            # Git stores a symlink's target string as its content, so that string is published too.
            # It is read as text and never followed, since what it points at is not part of the commit.
            return p, named + [("link", kind, value) for _, kind, value in text_hits(rooted(os.readlink(full)), p, lab)], None
        if not os.path.isfile(full):
            return p, named, None
        if p == ALLOWLIST:
            # Its path fields are refused by load_allowlist when they hold an identifier, so only the comments are read here.
            # The comments are free text, so they are read like any other file.
            with open(full, encoding="utf-8") as f:
                text = "".join(line for line in f if line.startswith("#"))
            return p, named + [("comment", kind, value) for _, kind, value in text_hits(text, p, lab)], None
        return p, named + list(scan(full, lab)), None
    except (OSError, EOFError, gzip.BadGzipFile, lzma.LZMAError, tarfile.TarError) as e:
        return p, None, type(e).__name__


def digest(hits):
    """A short digest of a file's identifier values, so a listed file that swaps one value for another fails."""
    # The values themselves are not stored, and the files they digest are public already.
    h = hashlib.sha256()
    for line in sorted(f"{name}\t{value}\n" for _, name, value in hits):
        h.update(line.encode())
    return h.hexdigest()[:16]


def evidence_account_spans(text):
    """Yield (start, end) of each account hack/check-evidence-identifiers.sh would refuse."""
    for m in EVIDENCE_ACCOUNT.finditer(text):
        group = next(g for g in "abcd" if m.group(g) is not None)
        yield m.start(group), m.end(group)
    for m in EVIDENCE_BUCKET.finditer(text):
        for d in EVIDENCE_DIGITS.finditer(m.group(0)):
            yield m.start() + d.start(), m.start() + d.end()


def redact_text(text, path, lab=None, evidence=False):
    """Return the text with every identifier replaced, and the number replaced per kind."""
    spans = []
    # Matched on the blanked text and replaced in the original, whose positions are the same.
    original, text = text, blanked(text)
    if evidence:
        spans += [(start, end, PLACEHOLDERS["aws account"], "aws account") for start, end in evidence_account_spans(text)]
        # Read from the original, because the evidence check does not blank escapes before it matches.
        spans += [(m.start(), m.end(), PLACEHOLDERS["home directory"], "home directory") for m in EVIDENCE_HOME.finditer(original)]
    for name, hits in KINDS:
        for pos, value in hits(text, path):
            spans.append((pos, pos + len(value), placeholder(name, value), name))
    # hack/check-evidence-identifiers.sh refuses every home path, the generic ones the scan lets through included.
    # A run archive is held to that check, so the redactor replaces them too and its success means the archive passes.
    for m in HOME.finditer(text):
        if m.group(2) in GENERIC_HOMES:
            spans.append((m.start(), m.end(), PLACEHOLDERS["home directory"], "home directory"))
    # The lab account is also replaced where no context marks it, since a runner knows the exact value it must hide.
    lab = lab_account() if lab is None else lab
    if lab:
        for m in re.finditer(r"(?<![0-9])" + lab + r"(?![0-9])", text):
            spans.append((m.start(), m.end(), "<lab-account>", "aws account"))
    spans.sort()
    out, last, counts = [], 0, {}
    for start, end, repl, name in spans:
        # Two kinds never claim the same characters in practice, and if they did the first one wins.
        if start < last:
            continue
        out.append(original[last:start])
        out.append(repl)
        last = end
        counts[name] = counts.get(name, 0) + 1
    out.append(original[last:])
    return "".join(out), counts


def redact_tree(top):
    """Rewrite every text file under top in place; return the counts, the tars left, the names, the links and the tars not checked."""
    total, skipped, named, linked, unchecked = {}, [], [], [], []
    for root, dirs, files in os.walk(top):
        # A directory's name is packed too, an empty one's and a symlinked one's included, and os.walk lists both here.
        for d in sorted(dirs):
            rel = os.path.relpath(os.path.join(root, d), top)
            if any(True for _ in name_hits(rel, lab_account())):
                named.append(rel)
            # A symlink is packed as its target string, which this does not rewrite, so one that holds an identifier is reported.
            if os.path.islink(os.path.join(root, d)) and text_hits(rooted(os.readlink(os.path.join(root, d))), rel, lab_account()):
                linked.append(rel)
        for name in sorted(files):
            path = os.path.join(root, name)
            # A name is not renamed here, since a scorer may read it, so one that holds an identifier is reported instead.
            rel = os.path.relpath(path, top)
            if any(True for _ in name_hits(rel, lab_account())):
                named.append(rel)
            if os.path.islink(path):
                if text_hits(rooted(os.readlink(path)), rel, lab_account()):
                    linked.append(rel)
                continue
            if path.endswith(TAR_SUFFIXES):
                # A tar is not rewritten member by member; the tree is meant to be redacted before it is packed.
                try:
                    # The scan lets some home paths through that the evidence check refuses, so they are looked for as well.
                    if any(True for _ in scan(path, lab_account())) or any(EVIDENCE_HOME.search(t) for _, _, t in read_texts(path)):
                        skipped.append(path)
                except (OSError, EOFError, gzip.BadGzipFile, lzma.LZMAError, tarfile.TarError) as e:
                    # A tar that cannot be read through is not known to be clean, so it is reported rather than passed.
                    unchecked.append((path, type(e).__name__))
                continue
            text = read_text(path)
            if text is None:
                continue
            new, counts = redact_text(text, path, evidence=True)
            if not counts:
                continue
            data = new.encode("utf-8", errors="surrogateescape")
            if path.endswith(".gz"):
                data = gzip.compress(data, mtime=0)
            elif path.endswith(".xz"):
                data = lzma.compress(data)
            with open(path, "wb") as f:
                f.write(data)
            for k, n in counts.items():
                total[k] = total.get(k, 0) + n
    return total, skipped, named, linked, unchecked


def tracked(root):
    out = subprocess.run(["git", "-C", root, "ls-files", "-z"], check=True, capture_output=True).stdout
    return [p for p in out.decode().split("\0") if p]


def account_tag(lab):
    """A four-hex-digit tag of the lab account, so a bare count is applied only to the account it was taken with."""
    # Sixteen bits leave about fifteen million twelve-digit accounts per tag, so the tag alone does not give the account back.
    # A full digest would, since every account can be hashed in minutes, and a keyed one would need a secret in every checkout.
    # Another account shares a tag one time in 65,536, and then its count is judged against this one's, as before tags existed.
    return hashlib.sha256(f"check-lab-identifiers bare:{lab}".encode()).hexdigest()[:4]


# A path can hold the lab account bare, as a run directory named after it, and only a machine that knows it would see it.
# The key masks every twelve-digit number instead, which covers any account and does not depend on knowing it.
PATH_NUMBER = re.compile(r"(?<![0-9])[0-9]{12}(?![0-9])")


def path_kinds(path, lab=""):
    """Return the kinds of identifier a path holds, a twelve-digit number counted as one."""
    kinds = {kind for _, kind, _ in text_hits(rooted(path), path, lab)}
    if PATH_NUMBER.search(path):
        kinds.add("twelve-digit number")
    return sorted(kinds)


def list_key(path):
    """Return the allowlist's name for a tracked path: the path itself, or a masked path and a tag when it holds an identifier."""
    # The allowlist is published, so a path naming an instance would be published again by its own line.
    # The masked path keeps the line readable, and the tag tells apart the paths that mask alike.
    # Four hex digits are too few to give back even an eight-digit resource id, as with the bare tag.
    # The key does not depend on the lab account, so every checkout reads the same list.
    if not path_kinds(path):
        return path
    shown = PATH_NUMBER.sub("<12-digits>", redact_text(rooted(path), path, "")[0])
    shown = shown if path.startswith("/") or not shown.startswith("/") else shown[1:]
    return shown + "#" + hashlib.sha256(f"check-lab-identifiers path:{path}".encode()).hexdigest()[:4]


def load_allowlist(root, lab=""):
    """Return {path: (count, digest)} and {tag: {path: bare count}} from the allowlist."""
    allowed, allowed_bare = {}, {}
    with open(os.path.join(root, ALLOWLIST), encoding="utf-8") as f:
        for n, raw in enumerate(f, 1):
            line = raw.rstrip("\n")
            if not line or line.startswith("#"):
                continue
            fields = line.split("\t")
            # A line naming a path in the clear would publish the identifier the scan exists to keep out.
            kinds = path_kinds(fields[-1], lab)
            if kinds:
                raise SystemExit(f"{ALLOWLIST}:{n}: the path holds an identifier ({', '.join(kinds)}); "
                                 "list it by the key --print-allowlist prints")
            if fields[0] == "bare":
                # A bare match is always the lab account itself, so its count and the account's tag pin it.
                if (len(fields) != 4 or not re.fullmatch(r"[0-9a-f]{4}", fields[1]) or not fields[2].isdigit()
                        or int(fields[2]) < 1):
                    raise SystemExit(f"{ALLOWLIST}:{n}: expected 'bare<TAB><tag><TAB><count><TAB><path>' with a count of at least 1")
                _, tag, count, path = fields
                if path in allowed_bare.setdefault(tag, {}):
                    raise SystemExit(f"{ALLOWLIST}:{n}: {masked(path)} has two bare lines for one account")
                allowed_bare[tag][path] = int(count)
                continue
            if len(fields) != 3 or not fields[0].isdigit() or int(fields[0]) < 1 or not re.fullmatch(r"[0-9a-f]{16}", fields[1]):
                raise SystemExit(f"{ALLOWLIST}:{n}: expected '<count><TAB><digest><TAB><path>' with a count of at least 1")
            count, dig, path = fields
            if path in allowed:
                raise SystemExit(f"{ALLOWLIST}:{n}: {masked(path)} is listed twice")
            allowed[path] = (int(count), dig)
    # Only a grandfathered file may keep bare occurrences, so a bare line cannot let a new file in on its own.
    for path in sorted({p for counts in allowed_bare.values() for p in counts} - set(allowed)):
        raise SystemExit(f"{ALLOWLIST}: {masked(path)} has a bare line but no line of its own")
    return allowed, allowed_bare


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", default=".")
    ap.add_argument("--print-allowlist", action="store_true")
    ap.add_argument("--redact", metavar="DIR", help="replace every identifier in the files under DIR, in place")
    args = ap.parse_args()

    error = lab_account_error()
    if error:
        print(f"check-lab-identifiers: {error}", file=sys.stderr)
        return 2

    if args.redact:
        # The directory is often an absolute path through the operator's home, and this output is kept with the run.
        shown_top = masked(args.redact)
        if not os.path.isdir(args.redact):
            print(f"check-lab-identifiers: {shown_top} is not a directory", file=sys.stderr)
            return 2
        total, skipped, named, linked, unchecked = redact_tree(args.redact)
        # The counts are printed so a caller can record what was replaced, and the values are not, for the same reason.
        summary = ", ".join(f"{n} {k}" for k, n in sorted(total.items())) or "nothing"
        print(f"redacted under {shown_top}: {summary}")
        for t in skipped:
            print(f"FAIL: {masked(t)} is a tar that holds identifiers; redact its tree before packing it", file=sys.stderr)
        for n in named:
            print(f"FAIL: {masked(n)} has an identifier in its name; rename it before the archive is packed", file=sys.stderr)
        for n in linked:
            print(f"FAIL: {masked(n)} is a symlink whose target holds an identifier; repoint it before the archive is packed", file=sys.stderr)
        for t, e in unchecked:
            print(f"FAIL: {masked(t)} could not be checked ({e}); redact its tree before packing it", file=sys.stderr)
        return 1 if skipped or named or linked or unchecked else 0
    root = args.root
    lab = lab_account()

    paths = []
    for p in tracked(root):
        full = os.path.join(root, p)
        # A file deleted in the working tree is not what the commit publishes, so it is left to the commit's own scan.
        if os.path.islink(full) or os.path.exists(full):
            paths.append((p, full, lab))

    found = {}
    bare = {}
    unreadable = []
    # The rows run to about half a gigabyte, and one process took 95 s over them, so the files are spread over the cores.
    with multiprocessing.Pool() as pool:
        for p, hits, error in pool.imap_unordered(scan_one, paths, chunksize=16):
            if error:
                unreadable.append((p, error))
                continue
            # A bare match counts only when this machine knows the account, so it stays out of the listed counts.
            counted = [h for h in hits if h[1] != "bare lab account"]
            if counted:
                found[p] = counted
            if len(counted) != len(hits):
                bare[p] = [h for h in hits if h[1] == "bare lab account"]

    # The allowlist names a file by its key, so the scan's results are keyed the same way before they are compared.
    keyed, shared = {}, set()
    for p in sorted(set(found) | set(bare)):
        k = list_key(p)
        if keyed.setdefault(k, p) != p:
            shared.add(k)
    found = {list_key(p): hits for p, hits in found.items()}
    bare = {list_key(p): hits for p, hits in bare.items()}

    if args.print_allowlist:
        for p in sorted(found):
            print(f"{len(found[p])}\t{digest(found[p])}\t{p}")
        # A file holding only bare occurrences gets no line, since the list is not a way to let a new file in.
        for p in sorted(set(bare) & set(found)):
            print(f"bare\t{account_tag(lab)}\t{len(bare[p])}\t{p}")
        if not lab:
            print("check-lab-identifiers: the lab account is not known, so no bare lines were printed", file=sys.stderr)
        return 0

    allowed, bare_by_tag = load_allowlist(root, lab)
    # Counts taken with another account say nothing about this one, which must then appear nowhere bare.
    allowed_bare = bare_by_tag.get(account_tag(lab), {}) if lab else {}
    failures = 0
    for p, e in unreadable:
        print(f"FAIL: {masked(p)} could not be read ({e}), so its content was not checked")
        failures += 1
    for k in sorted(shared):
        print(f"FAIL: two files share the key {k}, so their counts cannot be told apart; rename one")
        failures += 1
    for p in sorted(set(found) | set(allowed)):
        hits = found.get(p, [])
        have = len(hits)
        want, want_digest = allowed.get(p, (0, ""))
        if have == want and (have == 0 or digest(hits) == want_digest):
            continue
        failures += 1
        # The path is printed masked, because an identifier in a file's name would otherwise reach the CI log whole.
        shown = masked(keyed.get(p, p))
        if want == 0:
            print(f"FAIL: {shown} holds {have} identifier(s) and is not in {ALLOWLIST}")
        elif have == 0:
            print(f"FAIL: {shown} is listed with {want} but holds none (remove its line from {ALLOWLIST})")
        elif have == want:
            print(f"FAIL: {shown} holds its listed {want} identifier(s), but not the values {ALLOWLIST} pinned")
        else:
            print(f"FAIL: {shown} holds {have} identifier(s), {ALLOWLIST} allows exactly {want}")
        for loc, name, value in hits[:3]:
            print(f"  {shown}:{loc}: {value[:4]}… ({name})")
    # A listed file's bare matches are held to their own pinned count, so grandfathering a file does not exempt new ones.
    # They are judged only where the account is known, because elsewhere none was looked for.
    for p in sorted(set(bare) | set(allowed_bare)) if lab else []:
        have, want = len(bare.get(p, [])), allowed_bare.get(p, 0)
        if have == want:
            continue
        failures += 1
        shown = masked(keyed.get(p, p))
        print(f"FAIL: {shown} holds the lab account {have} time(s) with no AWS context, {ALLOWLIST} allows exactly {want}")
        for loc, _, _ in bare.get(p, [])[:3]:
            print(f"  {shown}:{loc}: (bare lab account)")

    if failures:
        print(f"check-lab-identifiers: {failures} finding(s)", file=sys.stderr)
        print(
            "Read the value from the environment or hack/lib/lab-env.sh, or replace it with a placeholder "
            "(<lab-account>, <instance-id>, <ip>, <vpc-id>, <home>, <sso-role>); hack/lib/redact-identifiers.sh does this for a run archive.",
            file=sys.stderr,
        )
        return 1
    known = "with the lab account known" if lab else "without the lab account, so bare occurrences were not looked for"
    print(f"check-lab-identifiers: {len(allowed)} grandfathered file(s) at their listed values, no other file holds an identifier ({known})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
