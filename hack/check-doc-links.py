#!/usr/bin/env python3
"""Fails when a tracked Markdown page links to a path in this repository that does not exist.

A link to a run directory is a claim that the evidence is there, and one swapped digit takes the evidence away without a sign.
Only relative links are read: whether a page elsewhere still exists is not a fact about this repository.
"""

import os
import re
import subprocess
import sys

LINK = re.compile(r"\]\(\s*<?([^)\s>]+)>?(?:\s+\"[^\"]*\")?\s*\)")
# Code shows a link's syntax and a comment holds one for later; neither is a link a reader can follow.
SKIPPED = re.compile(r"<!--.*?-->|^ {0,3}(```+|~~~+).*?^ {0,3}\1[`~]*\s*$|`[^`\n]*`", re.S | re.M)
ELSEWHERE = re.compile(r"[A-Za-z][A-Za-z0-9+.-]*:|#|/")


def links(text):
    """Every relative path the text links to, without its anchor."""
    # An inline code span can be a link's text, so it is emptied and not taken out.
    return [u.split("#")[0] for u in LINK.findall(SKIPPED.sub("", text)) if not ELSEWHERE.match(u)]


def broken(root, pages):
    """(page, link) for every link that ends nowhere, and how many links were read."""
    found, read = [], 0
    for page in pages:
        with open(os.path.join(root, page), encoding="utf-8") as f:
            for link in links(f.read()):
                read += 1
                if not os.path.exists(os.path.join(root, os.path.dirname(page), link)):
                    found.append((page, link))
    return found, read


def main():
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    listed = subprocess.run(["git", "-C", root, "ls-files", "-z", "*.md"], check=True, capture_output=True, text=True).stdout
    # A page deleted in the work tree is still listed until the deletion is staged.
    pages = [p for p in listed.split("\0") if p and os.path.exists(os.path.join(root, p))]
    found, read = broken(root, pages)
    for page, link in found:
        print(f"FAIL {page}: no such path: {link}")
    # Reading nothing would look like a pass.
    if not read:
        print("FAIL no relative link was read")
    if found or not read:
        return 1
    print(f"ok   {read} relative links in {len(pages)} pages resolve")
    return 0


if __name__ == "__main__":
    sys.exit(main())
