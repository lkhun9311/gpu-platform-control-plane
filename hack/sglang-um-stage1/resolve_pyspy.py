"""Gives py-spy frames from python/sglang/srt/mem_cache/kv/ their path back, so analyze.py can find them.

    resolve_pyspy.py SGLANG_PYTHON_DIR IN.txt OUT.txt

py-spy record without --full-filenames shortens each path to a tail ("kv/alloc/chain.py:88", "scheduler.py:2357"), and analyze.py looks for the
whole kv directory in the path, so stage 1's captures read as 0% kv until this ran.
A frame is resolved by that tail, its function name and its line: it is placed in a kv file only when that file's path ends with the tail and it defines
a function whose qualified name (py-spy prints co_qualname) matches the frame's and whose lines hold the frame's line, and no file outside kv/ does too.
A frame that matches both a kv file and another file is left as it is and counted as ambiguous, so the shares can only be understated, never invented.
"""

import ast
import os
import re
import sys

FRAME = re.compile(r"^(?P<func>.*) \((?P<file>[^()]*?):(?P<line>\d+)\)$")
KV_PREFIX = os.path.join("sglang", "srt", "mem_cache", "kv") + os.sep


def functions(path):
    """(qualname, first line, last line) of every function and method in PATH, with <locals> as CPython writes it."""
    try:
        tree = ast.parse(open(path, encoding="utf-8").read())
    except (SyntaxError, UnicodeDecodeError):
        return []
    out = []

    def walk(node, prefix):
        for ch in ast.iter_child_nodes(node):
            if isinstance(ch, (ast.FunctionDef, ast.AsyncFunctionDef)):
                q = prefix + ch.name
                first = min([ch.lineno] + [d.lineno for d in ch.decorator_list])
                out.append((q, first, ch.end_lineno))
                walk(ch, q + ".<locals>.")
            elif isinstance(ch, ast.ClassDef):
                walk(ch, prefix + ch.name + ".")
            else:
                walk(ch, prefix)

    walk(tree, "")
    return out


def index(root):
    """Base name to [(path relative to root, functions)] over every .py file under root/sglang."""
    by_base = {}
    for dirpath, _, files in os.walk(os.path.join(root, "sglang")):
        for f in files:
            if f.endswith(".py"):
                p = os.path.join(dirpath, f)
                by_base.setdefault(f, []).append((os.path.relpath(p, root), functions(p)))
    return by_base


def holds(funcs, name, line):
    return any((q == name or q.endswith("." + name) or name.endswith("." + q)) and a <= line <= b for q, a, b in funcs)


def main():
    root, src, dst = sys.argv[1:4]
    by_base = index(root)
    kv_bases = {b for b, entries in by_base.items() if any(rel.startswith(KV_PREFIX) for rel, _ in entries)}
    cache = {}
    stats = {"frames": 0, "kv_resolved": 0, "ambiguous": 0, "kv_base_unmatched": 0}

    def resolve(fr):
        m = FRAME.match(fr)
        if not m or os.path.basename(m.group("file")) not in kv_bases:
            return fr, None
        key = (m.group("func"), m.group("file"), int(m.group("line")))
        if key not in cache:
            func, tail, line = key
            hits = [rel for rel, funcs in by_base[os.path.basename(tail)]
                    if (rel == tail or rel.endswith(os.sep + tail)) and holds(funcs, func, line)]
            kv = [h for h in hits if h.startswith(KV_PREFIX)]
            if len(kv) == 1 and len(hits) == 1:
                cache[key] = (f"{func} ({kv[0]}:{line})", "kv_resolved")
            elif kv:
                cache[key] = (fr, "ambiguous")
            else:
                cache[key] = (fr, "kv_base_unmatched" if not hits else None)
        return cache[key]

    with open(src, errors="replace") as fin, open(dst, "w") as fout:
        for raw in fin:
            line = raw.rstrip("\n")
            stack, _, count = line.rpartition(" ")
            if not count.isdigit():
                fout.write(raw)
                continue
            n = int(count)
            out = []
            for fr in stack.split(";"):
                new, kind = resolve(fr)
                stats["frames"] += n
                if kind:
                    stats[kind] += n
                out.append(new)
            fout.write(";".join(out) + " " + count + "\n")
    print(" ".join(f"{k}={v}" for k, v in stats.items()))


if __name__ == "__main__":
    main()
