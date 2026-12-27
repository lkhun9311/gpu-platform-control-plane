"""Reads the repository statically and says whether what a drawing names still exists and still says what the drawing says.

No terraform, no cluster and no third-party module.
A source is one of these; `?path=value` after it asserts a value, and several assertions are joined with `&`.
`path=` with no value asserts that the path is not set:

    tf:cluster/module.vpc?single_nat_gateway=true          a block of infra/aws/<root>, by its Terraform address
    tf:cluster/local.gpu_capacity?gpu_single="SPOT"        also var.<name> and local.<name>
    k8s:config/gateway/service.yaml#Service/gateway?spec.type=ClusterIP
    go:internal/gateway/tenant.go#Server.resolveTenant     a function, a method or a type
    crd:InferenceDeployment#spec.model.storageUri          a field of an exported kind in api/v1
    text:hack/lib/gpu-ttl.sh#ttl_arm()                     a literal string in a file that is none of the above
    path:results/2026-12-09-routing-2x2/README.md          a file or a directory
    manual:<reason>                                        nothing in the repository can show it
"""
import functools
import os
import re
import subprocess

TF_ROOTS = ('bootstrap', 'cluster', 'argo-bootstrap')
WORKLOADS = ('Deployment', 'DaemonSet', 'StatefulSet', 'CronJob', 'Job')
EXPOSURES = ('Ingress', 'Gateway', 'HTTPRoute', 'GRPCRoute', 'TCPRoute', 'TLSRoute')
# Packages whose every file is a part of a drawing, so a new file in one of them is a new part.
GO_PARTS = ('internal/gateway', 'internal/controller', 'internal/webhook/v1')

# Terraform types where every resource is a part of its own; of the others a drawing shows the type once.
TF_EACH = ('aws_lambda_function', 'aws_ecr_repository', 'aws_vpc_endpoint', 'aws_lb', 'aws_instance')


def _tf_item(addr):
    kind = addr.split('.')[0]
    return addr if kind in TF_EACH else kind


class Unreadable(ValueError):
    """A file holds something these readers do not understand; reading on would let a part of it go unnoticed."""

    def __init__(self, line, why):
        super().__init__(f'line {line}: {why}')
        self.line, self.why = line, why


# ---------- Terraform
class _Hcl:
    """Enough of HCL to read blocks, their arguments and object literals; every other value is kept as its text.

    Whatever it does not know, and every end of the file inside something open, is an Unreadable.
    """

    KEY = re.compile(r'[A-Za-z_][\w.\-/]*|\d+|\([^()\n]*\)')
    FOR = re.compile(r'\{(\s|#[^\n]*\n|//[^\n]*\n)*for\b')
    HEREDOC = re.compile(r'<<-?([A-Za-z_]\w*)[ \t\r]*\n')
    CLOSES = {'(': ')', '[': ']', '{': '}'}

    def __init__(self, text):
        self.s, self.i, self.n = text, 0, len(text)

    def line(self, at):
        return self.s.count('\n', 0, at) + 1

    def bad(self, why, at=None):
        return Unreadable(self.line(min(self.i if at is None else at, self.n)), why)

    def here(self):
        """The character at the reader, or an empty string at the end of the file."""
        return self.s[self.i] if self.i < self.n else ''

    def comment(self):
        """Moves past a comment that starts here; a line comment may end with the file."""
        if self.here() == '#' or self.s.startswith('//', self.i):
            end = self.s.find('\n', self.i)
            self.i = self.n if end < 0 else end
            return True
        if self.s.startswith('/*', self.i):
            end = self.s.find('*/', self.i + 2)
            if end < 0:
                raise self.bad('a comment that does not end')
            self.i = end + 2
            return True
        return False

    def skip(self, newlines=True, commas=False):
        blank = ' \t\r' + ('\n' if newlines else '') + (',' if commas else '')
        while self.i < self.n and (self.s[self.i] in blank or self.comment()):
            if self.i < self.n and self.s[self.i] in blank:
                self.i += 1

    def string(self):
        """Moves past a quoted string whose interpolations may hold strings themselves."""
        s, start = self.s, self.i
        self.i += 1
        while True:
            c = self.here()
            if c in ('', '\n'):
                raise self.bad('a string that does not end', start)
            if c == '"':
                self.i += 1
                return s[start:self.i]
            if c == '\\':
                self.i += 2
            elif s.startswith(('$${', '%%{'), self.i):
                self.i += 3
            elif s.startswith(('${', '%{'), self.i):
                self.i += 2
                self.nested('}', start)
            else:
                self.i += 1

    def nested(self, close, start):
        """Moves past everything up to the bracket that closes what was opened at start."""
        open_ = [close]
        while open_:
            c = self.here()
            if not c:
                raise self.bad(f'an expression that misses its {open_[-1]!r}', start)
            if c == '"':
                self.string()
            elif not self.comment():
                if c in self.CLOSES:
                    open_.append(self.CLOSES[c])
                elif c in ')]}' and c != open_.pop():
                    raise self.bad(f'a {c!r} that closes nothing')
                self.i += 1

    def expression(self):
        """The text of a value up to the end of its line, without comments and with single spaces."""
        s, out, open_, start = self.s, [], [], self.i
        while self.i < self.n:
            c = s[self.i]
            if c == '"':
                out.append(self.string())
                continue
            m = self.HEREDOC.match(s, self.i)
            if m:
                end = re.compile(r'^[ \t]*' + m.group(1) + r'[ \t\r]*$', re.M).search(s, m.end())
                if not end:
                    raise self.bad(f'a heredoc that misses its {m.group(1)}')
                out.append(s[self.i:end.end()])
                self.i = end.end()
                continue
            if self.comment():
                out.append(' ')
                continue
            if c == '{' and not open_ and re.search(r'[\w")\]]\s*$', ''.join(out)):
                raise self.bad('a block where a value was expected')
            if c in self.CLOSES:
                open_.append(self.CLOSES[c])
            elif c in ')]}':
                if not open_:
                    break
                if c != open_.pop():
                    raise self.bad(f'a {c!r} that closes nothing')
            elif not open_ and c in '\n,':
                break
            elif c in "$`'@;^~\\":
                raise self.bad(f'cannot read {c!r} in a value')
            out.append(c)
            self.i += 1
        if open_:
            raise self.bad(f'an expression that misses its {open_[-1]!r}', start)
        text = re.sub(r'\s+', ' ', ''.join(out)).strip()
        if not text or text.startswith('=') or re.search(r'(?<![=!<>])=(?![=>])', re.sub(r'"(\\.|[^"\\])*"', '""', text)) and '{' not in text and '<<' not in text:
            raise self.bad('no value this reader understands', start)
        return text

    def body(self, inner=False):
        """The arguments and blocks of one body; inner is a body that a brace must close."""
        out, start = {}, self.i
        while True:
            self.skip(commas=inner)
            c, at = self.here(), self.i
            if not c:
                if inner:
                    raise self.bad("a block that misses its '}'", start)
                return out
            if c == '}':
                if not inner:
                    raise self.bad("a '}' that closes nothing")
                self.i += 1
                return out
            m = self.KEY.match(self.s, self.i)
            if m:
                key, self.i = m.group(0), m.end()
            elif c == '"':
                key = self.string()[1:-1]
            else:
                raise self.bad(f'cannot read {self.s[at:at + 20]!r}')
            labels = []
            self.skip(newlines=False)
            while self.here() == '"' or self.KEY.match(self.s, self.i):
                if self.here() == '"':
                    labels.append(self.string()[1:-1])
                else:
                    word = self.KEY.match(self.s, self.i)
                    labels.append(word.group(0))
                    self.i = word.end()
                self.skip(newlines=False)
            c = self.here()
            if c and c in '=:' and not labels and not self.s.startswith('==', self.i):
                self.i += 1
                self.skip(newlines=False)
                if self.here() == '{' and not self.FOR.match(self.s, self.i):
                    self.i += 1
                    value = self.body(inner=True)
                else:
                    value = self.expression()
                if key in out:
                    raise self.bad(f'{key} is set twice', at)
                self.skip(newlines=False)
                if self.here() not in ('', '\n', ',', '}'):
                    raise self.bad(f'cannot read {self.s[self.i:self.i + 20]!r} after a value')
                out[key] = value
            elif c == '{':
                self.i += 1
                name = '.'.join([key] + labels)
                block = self.body(inner=True)
                block['@line'] = str(self.line(at))
                self.skip(newlines=False)
                if self.here() not in ('', '\n', '}'):
                    raise self.bad(f'cannot read {self.s[self.i:self.i + 20]!r} after a block')
                k = 1
                while name in out:
                    k += 1
                    name = '.'.join([key] + labels) + f'[{k}]'
                out[name] = block
            else:
                raise self.bad(f'cannot read {self.s[at:at + 20]!r}', at)


# ---------- YAML
class _Yaml:
    """The YAML that manifests are written in: block and flow collections, and plain, quoted and block scalars.

    Every scalar is kept as its text.
    An anchor on the value of a key and an alias of it are followed.
    Tags, directives, merges, complex keys and whatever else it does not know are an Unreadable.
    """

    ESCAPES = {'n': '\n', 't': '\t', 'r': '\r', '0': '\0', '"': '"', '\\': '\\', '/': '/', ' ': ' '}
    BLOCK = re.compile(r'[|>]([1-9]?[-+]?|[-+][1-9])([ \t]+#.*|[ \t]*)$')

    def __init__(self, rows):
        # Rows are (line number, text without its end).
        self.rows, self.i, self.anchors = rows, 0, {}

    def bad(self, why, at=None):
        at = min(self.i if at is None else at, len(self.rows) - 1)
        return Unreadable(self.rows[at][0], why)

    def next(self):
        """The indentation and text of the next row that holds something, or (-1, '') at the end."""
        while self.i < len(self.rows):
            s = self.rows[self.i][1]
            body = s.lstrip(' ')
            if body.startswith('\t') and body.strip() and not body.strip().startswith('#'):
                raise self.bad('a tab in the indentation')
            if body.strip() and not body.strip().startswith('#'):
                return len(s) - len(body), body.rstrip()
            self.i += 1
        return -1, ''

    def document(self):
        if self.next()[0] < 0:
            return None
        out = self.block(0)
        if self.next()[0] >= 0:
            raise self.bad('a row that belongs to nothing above it')
        return out

    # ---------- block collections
    def block(self, least):
        ind, body = self.next()
        if ind < least:
            return ''
        if body == '-' or body.startswith('- '):
            return self.sequence(ind)
        if self.key(body):
            return self.mapping(ind)
        return self.value(body, ind, least - 1)

    def key(self, body):
        """(key, rest of the row) when the row starts a mapping entry."""
        if body[0] in '"\'':
            text, end = self.quoted(body, 0, one_row=True)
            m = re.match(r'[ \t]*:([ \t]+|$)', body[end:]) if end else None
            return (text, body[end + m.end():]) if m else None
        if body[0] in '[{|>%@`&*!,]}#':
            return None
        m = re.match(r'(.*?)[ \t]*:([ \t]+|$)', body)
        if not m or re.search(r'[ \t]#', m.group(1)):
            return None
        if '\t' in m.group(1):
            raise self.bad('a tab in a key')
        return m.group(1), body[m.end():]

    def mapping(self, ind):
        out = {}
        while True:
            k, body = self.next()
            if k < ind:
                return out
            entry = self.key(body) if k == ind else None
            if k > ind or body == '-' or body.startswith(('- ', '? ')) or not entry:
                raise self.bad(f'cannot read {body[:30]!r} in a mapping')
            name, rest = entry
            if name in out or name == '<<' or name == '':
                raise self.bad(f'the key {name!r} is empty, merged or set twice')
            anchor = re.match(r'&([\w-]+)([ \t]+|$)', rest)
            rest = rest[anchor.end():] if anchor else rest
            if rest and not rest.startswith('#'):
                out[name] = self.value(rest, len(self.rows[self.i][1].rstrip()) - len(rest), ind)
            else:
                self.i += 1
                k, body = self.next()
                if k > ind:
                    out[name] = self.block(ind + 1)
                elif k == ind and (body == '-' or body.startswith('- ')):
                    out[name] = self.sequence(ind)
                else:
                    out[name] = ''
            if anchor:
                self.anchors[anchor.group(1)] = out[name]

    def sequence(self, ind):
        out = []
        while True:
            k, body = self.next()
            if k < ind or (k == ind and body != '-' and not body.startswith('- ')):
                return out
            if k > ind:
                raise self.bad(f'cannot read {body[:30]!r} in a list')
            rest = body[1:].lstrip(' ')
            if not rest or rest.startswith('#'):
                self.i += 1
                out.append(self.block(ind + 1) if self.next()[0] > ind else '')
                continue
            inner = ind + len(body) - len(rest)
            if rest.startswith('- ') or rest == '-' or self.key(rest):
                self.rows[self.i] = (self.rows[self.i][0], ' ' * inner + rest)
                out.append(self.block(inner))
            else:
                out.append(self.value(rest, inner, ind))

    # ---------- scalars and flow collections; each leaves the reader on the row after it
    def value(self, rest, col, ind):
        """The value that starts with rest at column col, inside a collection indented by ind."""
        if rest[0] in '|>':
            return self.literal(rest, ind)
        alias = re.fullmatch(r'\*([\w-]+)([ \t]+#.*)?', rest)
        if alias and alias.group(1) in self.anchors:
            self.i += 1
            if self.next()[0] > ind:
                raise self.bad('a value under an alias')
            return self.anchors[alias.group(1)]
        if rest[0] in '"\'':
            text, end = self.quoted(rest, 0)
            self.close(rest if end is None else rest[end:], end)
            return text
        if rest[0] in '[{':
            return self.flow(col)
        if rest[0] in '&*!%@`,]}#' or rest.startswith(('? ', '- ')) or rest == '-':
            raise self.bad(f'cannot read {rest[:30]!r}')
        return self.plain(rest, ind)

    def close(self, tail, end):
        if end is not None:
            if tail.strip() and not re.match(r'[ \t]+#', tail):
                raise self.bad(f'cannot read {tail.strip()[:30]!r} after a string')
            self.i += 1

    def plain(self, rest, ind):
        parts, at = [], self.i
        while True:
            m = re.search(r'(^|[ \t])#', rest)
            text = rest[:m.start()] if m else rest
            if re.search(r':([ \t]|$)', text.rstrip()):
                raise self.bad(f'a second value in {text.strip()[:30]!r}')
            if '\t' in text.strip():
                raise self.bad('a tab in a value')
            parts.append(text.strip())
            self.i += 1
            if self.i >= len(self.rows):
                break
            s = self.rows[self.i][1]
            k = len(s) - len(s.lstrip(' '))
            if m or not s.strip():
                # A comment or an empty row ends the scalar here; text that goes on after it is not understood.
                k, body = self.next()
                if k > ind:
                    raise self.bad(f'cannot read {body[:30]!r} after a value')
                break
            if k <= ind or s.strip().startswith('#'):
                break
            rest = s.strip()
        if self.i < len(self.rows):
            k, body = self.next()
            if k > ind:
                raise self.bad(f'cannot read {body[:30]!r} after a value', None)
        if at == self.i:
            raise self.bad('a value that does not end')
        return ' '.join(parts)

    def literal(self, rest, ind):
        if not self.BLOCK.match(rest):
            raise self.bad(f'cannot read {rest[:30]!r}')
        self.i += 1
        # The first row that holds something sets the indentation, unless the header gives it.
        given = re.search(r'\d', rest.split('#')[0])
        lines, least = [], ind + int(given.group(0)) if given else None
        while self.i < len(self.rows):
            s = self.rows[self.i][1]
            k = len(s) - len(s.lstrip(' '))
            if s.strip():
                if k <= ind:
                    break
                least = k if least is None else least
                if k < least:
                    if s.strip().startswith('#'):
                        break
                    raise self.bad('a row that is indented less than its block of text')
            lines.append(s)
            self.i += 1
        least = least or 0
        return '\n'.join(s[least:] for s in lines).rstrip('\n')

    def quoted(self, s, at, one_row=False):
        """The text of the string that starts at s[at], and where it ends on its last row.

        A string may go on over rows; the end is then None and the reader stands on the row after it.
        """
        mark, out, i, first = s[at], [], at + 1, self.i
        rows = 0
        while True:
            if i >= len(s):
                if one_row:
                    return '', None
                rows += 1
                if first + rows >= len(self.rows):
                    raise self.bad('a string that does not end', first)
                out.append(' ')
                s, i = self.rows[first + rows][1].strip(), 0
                continue
            c = s[i]
            if c == mark and mark == "'" and s.startswith("''", i):
                out.append("'")
                i += 2
            elif c == mark:
                if rows:
                    self.i = first + rows
                    self.close(s[i + 1:], i + 1)
                    return ''.join(out), None
                return ''.join(out), i + 1
            elif c == '\\' and mark == '"':
                e = s[i + 1:i + 2]
                width = {'x': 2, 'u': 4, 'U': 8}.get(e)
                code = s[i + 2:i + 2 + width] if width else ''
                if width and re.fullmatch(r'[0-9A-Fa-f]{%d}' % width, code) and int(code, 16) < 0x110000:
                    out.append(chr(int(code, 16)))
                    i += 2 + width
                elif not e and not one_row:
                    i += 1
                elif e in self.ESCAPES and e:
                    out.append(self.ESCAPES[e])
                    i += 2
                elif one_row:
                    return '', None
                else:
                    raise self.bad(f'the escape \\{e}')
            else:
                out.append(c)
                i += 1

    def flow(self, col):
        """A collection in brackets, which may go on over rows."""
        start = self.i
        text = '\n'.join([self.rows[start][1][col:]] + [r[1] for r in self.rows[start + 1:]])
        value, end = self._flow(text, 0, start)
        used = text.count('\n', 0, end)
        tail = text[end:].split('\n', 1)[0]
        self.i = start + used
        self.close(tail, end)
        return value

    def _flow(self, t, i, row):
        def fail(why):
            return self.bad(why, row + t.count('\n', 0, min(i, len(t))))

        def blank():
            nonlocal i
            while i < len(t):
                if t[i] in ' \n':
                    i += 1
                elif t[i] == '#' and (i == 0 or t[i - 1] in ' \n'):
                    end = t.find('\n', i)
                    i = len(t) if end < 0 else end
                else:
                    return

        def item():
            nonlocal i
            if i >= len(t):
                raise fail('a bracket that does not close')
            c = t[i]
            if c in '[{':
                value, i = self._flow(t, i, row)
                return value
            if c in '"\'':
                end = t.find('\n', i)
                text, stop = self.quoted(t[i:len(t) if end < 0 else end], 0, one_row=True)
                if stop is None:
                    raise fail('a string that does not end on its row')
                i += stop
                return text
            m = re.compile(r'[^\s,\[\]{}#&*!|>%@`"\'?:-][^,\[\]{}\n]*|[-?:][^\s,\[\]{}][^,\[\]{}\n]*').match(t, i)
            if not m:
                raise fail(f'cannot read {t[i:i + 20]!r}')
            text = re.split(r':(?=[ \t]|$)|[ \t]#', m.group(0), maxsplit=1)[0]
            i += len(text)
            return text.strip()

        close, out = {'[': ']', '{': '}'}[t[i]], [] if t[i] == '[' else {}
        i += 1
        while True:
            blank()
            if i >= len(t):
                raise fail('a bracket that does not close')
            if t[i] == close:
                return out, i + 1
            value = item()
            blank()
            if close == '}':
                if not isinstance(value, str) or value in out:
                    raise fail('a key that is a collection or is set twice')
                # A merge key would bring in fields this reader does not see, so the object could lose its kind unnoticed.
                if value == '<<':
                    raise fail('a merge key')
                key, value = value, ''
                if t[i:i + 1] == ':':
                    i += 1
                    blank()
                    value = '' if t[i:i + 1] in (',', '}') else item()
                    blank()
                out[key] = value
            else:
                if t[i:i + 1] == ':':
                    raise fail('a mapping without braces in a list')
                out.append(value)
            if t[i:i + 1] == ',':
                i += 1
            elif t[i:i + 1] != close:
                raise fail(f'cannot read {t[i:i + 20]!r}' if i < len(t) else 'a bracket that does not close')


@functools.lru_cache(maxsize=None)
def yaml_docs(text):
    """The documents of a manifest as (line it starts on, its value)."""
    if '\0' in text:
        raise Unreadable(1, 'a NUL byte')
    docs, rows, ended = [], [], False
    for n, row in enumerate(text.lstrip('\ufeff').split('\n') + [None], 1):
        row = row if row is None else row.rstrip('\r')
        marker = row is None or re.match(r'(---|\.\.\.)([ \t]|$)', row)
        if not marker:
            if row.startswith('%') and not any(r.strip() for _, r in rows):
                raise Unreadable(n, 'a YAML directive')
            if ended and row.strip() and not row.strip().startswith('#'):
                raise Unreadable(n, 'text after the end of a document')
            rows.append((n, row))
            continue
        if rows:
            reader = _Yaml(rows)
            first = reader.next()[0]
            if first >= 0:
                line = reader.rows[reader.i][0]
                docs.append((line, reader.document()))
        rows = []
        if row is not None:
            ended = row.startswith('...')
            tail = row[3:].strip()
            if tail and not tail.startswith('#'):
                raise Unreadable(n, 'a document that starts on its marker')
    return docs


class Repo:
    def __init__(self, root, overlay=None):
        """overlay replaces files by path, or removes them where its text is None; the tests change the repository with it."""
        self.root, self.overlay = root, overlay or {}
        self._cache = {}
        # What could not be read, as findings: a file left out in silence could hold what a drawing must show.
        self.problems = []
        p = subprocess.run(['git', '-C', root, 'ls-files', '-co', '--exclude-standard'], capture_output=True, text=True, check=True)
        have = {f for f in p.stdout.split('\n') if f and os.path.exists(os.path.join(root, f))}
        self.files = sorted((have | set(self.overlay)) - {f for f, text in self.overlay.items() if text is None})

    def read(self, path):
        if path in self.overlay:
            return self.overlay[path]
        with open(os.path.join(self.root, path), encoding='utf-8') as f:
            return f.read()

    def _read_with(self, path, reader, empty):
        """reader's answer for one file, or empty and a problem that names the file and the line."""
        try:
            return reader(self.read(path))
        except Unreadable as e:
            self.problem(path, e.line, e.why)
        except UnicodeDecodeError:
            self.problem(path, 1, 'the file is not UTF-8')
        except RecursionError:
            self.problem(path, 1, 'the file is nested too deep')
        return empty

    def problem(self, path, line, why):
        found = f'{path}:{line}: hack/architecture/sources.py cannot read this: {why}; write it in a form the reader knows, or teach the reader'
        if found not in self.problems:
            self.problems.append(found)

    def _memo(self, key, make):
        if key not in self._cache:
            self._cache[key] = make()
        return self._cache[key]

    # ---------- indexes
    def terraform(self, root):
        def make():
            out = {}
            for f in self.files:
                if os.path.dirname(f) == f'infra/aws/{root}' and f.endswith(('.tf.json', '.tofu')):
                    self.problem(f, 1, 'Terraform that is not in a .tf file')
                if os.path.dirname(f) == f'infra/aws/{root}' and f.endswith('.tf'):
                    body = self._read_with(f, lambda text: _Hcl(text).body(), {})
                    for k, v in body.items():
                        kind, _, name = k.partition('.')
                        if kind == 'resource':
                            out[name] = (f, v)
                        elif kind == 'variable':
                            out['var.' + name] = (f, v)
                        elif kind in ('module', 'data', 'output'):
                            out[k] = (f, v)
                        elif k.startswith('locals') and isinstance(v, dict):
                            out.update({'local.' + n: (f, x) for n, x in v.items() if n != '@line'})
            return out
        return self._memo(('tf', root), make)

    def manifests(self, path):
        def make():
            out = []
            for line, doc in self._read_with(path, yaml_docs, []):
                # A List holds objects of its own.
                many = doc.get('items') if isinstance(doc, dict) and str(doc.get('kind', '')).endswith('List') else None
                for one in many if isinstance(many, list) else [doc]:
                    if isinstance(one, dict) and 'kind' in one:
                        for part in ('metadata', 'spec'):
                            if not isinstance(one.get(part, {}), dict) and one[part] != '':
                                self.problem(path, line, f'{part} of a {one["kind"]} is not a mapping')
                                one = {**one, part: {}}
                    out.append((line, one))
            return out
        return self._memo(('k8s', path), make)

    def go(self, path):
        def make():
            text, out = self._read_with(path, str, ''), {}
            for m in re.finditer(r'^func (?:\(\w*\s*\*?(\w+)(?:\[[^\]]*\])?\) )?(\w+)', text, re.M):
                out[f'{m.group(1)}.{m.group(2)}' if m.group(1) else m.group(2)] = text.count('\n', 0, m.start()) + 1
            for m in re.finditer(r'^(?:type )?\t?(\w+)(?:\[[^\]]*\])? (?:struct|interface|func|map|\[\]|string|int)', text, re.M):
                out.setdefault(m.group(1), text.count('\n', 0, m.start()) + 1)
            return out
        return self._memo(('go', path), make)

    def kinds(self):
        """Exported kinds of api/v1: kind to (file, line, struct name), and the fields of every struct."""
        def make():
            structs, kinds = {}, {}
            for f in self.files:
                if os.path.dirname(f) == 'api/v1' and f.endswith('.go') and not f.endswith(('_test.go', 'zz_generated.deepcopy.go')):
                    text = self._read_with(f, str, '')
                    for m in re.finditer(r'^type (\w+) struct \{\n(.*?)^\}', text, re.M | re.S):
                        at = text.count('\n', 0, m.start()) + 1
                        fields = {}
                        for n, ln in enumerate(m.group(2).split('\n')):
                            q = re.match(r'^\t\w+\s+([\w.*\[\]]+)\s+`json:"(\w+)', ln)
                            if q:
                                fields[q.group(2)] = (q.group(1).replace('[]', '').lstrip('*'), at + 1 + n)
                            elif re.search(r'`.*json:"\w', ln) and not re.match(r'\s*(//|metav1\.(Object|List)Meta\s)', ln):
                                self.problem(f, at + 1 + n, 'a field with a JSON name in a form this reader does not know')
                        structs[m.group(1)] = fields
                        if re.search(r'^\tmetav1\.TypeMeta', m.group(2), re.M) and 'spec' in fields:
                            kinds[m.group(1)] = (f, at)
                    for m in re.finditer(r'SchemeBuilder\.Register\(([^)]*)', text):
                        for kind in re.findall(r'&(\w+)\{', m.group(1)):
                            if kind not in kinds and not kind.endswith('List'):
                                self.problem(f, text.count('\n', 0, m.start()) + 1, f'the registered kind {kind}, whose type it did not find')
            return kinds, structs
        return self._memo('kinds', make)

    # ---------- one source
    def resolve(self, src):
        """None when the source holds, otherwise what is wrong with it."""
        kind, _, rest = src.partition(':')
        if kind == 'manual':
            return None if len(rest.split()) >= 3 else 'a manual source needs its reason'
        rest, _, asserts = rest.partition('?') if kind in ('tf', 'k8s') else (rest, '', '')
        path, _, name = rest.partition('#')
        if kind == 'tf':
            root, _, addr = rest.partition('/')
            blocks = self.terraform(root) if root in TF_ROOTS else {}
            if addr not in blocks:
                return f'infra/aws/{root} has no {addr}'
            return self._assert(f'infra/aws/{root} {addr}', blocks[addr][1], asserts)
        if kind == 'crd':
            kinds, structs = self.kinds()
            if path not in kinds:
                return f'api/v1 exports no kind {path}'
            struct = path
            for part in filter(None, name.split('.')):
                if part not in structs.get(struct, {}):
                    return f'kind {path} has no field {name}'
                struct = structs[struct][part][0]
            return None
        if kind not in ('k8s', 'go', 'text', 'path'):
            return f'unknown kind of source {kind!r}'
        if path not in self.files and not (kind == 'path' and any(f.startswith(path.rstrip('/') + '/') for f in self.files)):
            return f'{path} does not exist'
        if kind == 'k8s':
            for _, doc in self.manifests(path):
                if isinstance(doc, dict) and f'{doc.get("kind")}/{(doc.get("metadata") or {}).get("name")}' == name:
                    return self._assert(f'{path} {name}', doc, asserts)
            return f'{path} holds no {name}'
        if kind == 'go':
            return None if name in self.go(path) else f'{path} has no {name}'
        if kind == 'text':
            return None if name and name in self._read_with(path, str, '') else f'{path} does not say {name!r}'
        return None

    @staticmethod
    def _assert(what, body, asserts):
        for a in filter(None, asserts.split('&')):
            key, _, want = a.partition('=')
            have = body
            if key != '.':
                for part in key.split('.'):
                    if isinstance(have, list) and part.isdigit() and int(part) < len(have):
                        have = have[int(part)]
                    else:
                        have = have.get(part) if isinstance(have, dict) else None
            if have != (want or None):
                return f'{what}: {key} is {have if have is not None else "not set"}, and the drawing says {want or "not set"}'
        return None

    # ---------- what there is to draw
    def inventory(self):
        """Every part the drawings must show or the ignore list must name: item to (file, line, layout that fits it)."""
        out = {}
        for root in TF_ROOTS:
            for addr, (f, body) in self.terraform(root).items():
                line = int(body.get('@line', 1)) if isinstance(body, dict) else 1
                if addr.startswith('module.'):
                    out.setdefault(f'tf:{root}/{addr}', (f, line, 'j.py'))
                elif not addr.startswith(('var.', 'local.', 'data.', 'output.')):
                    out.setdefault(f'tf:{root}/{_tf_item(addr)}', (f, line, 'j.py'))
        kinds, structs = self.kinds()
        for k, (f, line) in kinds.items():
            out[f'crd:{k}'] = (f, line, 'h.py')
            for half in ('spec', 'status'):
                for field, (_, at) in structs.get(structs[k].get(half, ('',))[0], {}).items():
                    out[f'crd:{k}#{half}.{field}'] = (f, at, 'h.py')
        for f in self.files:
            top = f.split('/')[0]
            if top in ('config', 'services') and f.endswith(('.yaml', '.yml', '.yaml.tmpl')) and '/src/' not in f:
                for line, doc in self.manifests(f):
                    if not isinstance(doc, dict):
                        continue
                    kind, meta = doc.get('kind', ''), doc.get('metadata') or {}
                    name = meta.get('name', '') if isinstance(meta, dict) else ''

                    def add(what, layout):
                        # An object is its file, kind and name: one of the same name in another file or namespace is another part.
                        item = f'k8s:{f}#{what}'
                        if item in out:
                            item += '@' + str((meta if isinstance(meta, dict) else {}).get('namespace') or line)
                        out[item] = (f, line, layout)

                    if os.path.basename(f).startswith('kustomization.'):
                        # A chart or a remote base deploys what no file here names.
                        for part in ('resources', 'helmCharts'):
                            if not isinstance(doc.get(part) or [], list):
                                self.problem(f, line, f'{part} is not a list')
                        for one in [x for part in ('resources', 'helmCharts') if isinstance(doc.get(part), list) for x in doc[part]]:
                            if isinstance(one, dict) or '://' in one or re.match(r'[\w.-]+\.\w+/', one):
                                add(f'remote/{one.get("name") if isinstance(one, dict) else one}', 'a.py')
                    if kind in WORKLOADS:
                        add(f'{kind}/{name}', 'a.py')
                    elif kind == 'Application':
                        add(f'{kind}/{name}', 'e.py')
                    elif kind in ('ValidatingAdmissionPolicy', 'Certificate', 'Issuer', 'ClusterIssuer', 'CertificateRequest'):
                        add(f'{kind}/{name}', 'b.py')
                    elif kind in EXPOSURES or (kind == 'Service' and (doc.get('spec') or {}).get('type') in ('LoadBalancer', 'NodePort')):
                        add(f'{kind}/{name}', 'j.py')
            elif top == 'services' and f.endswith('.proto'):
                text = self._read_with(f, str, '')
                for m in re.finditer(r'^\s*service\s+(\w+)', text, re.M):
                    out[f'rpc:{m.group(1)}'] = (f, text.count('\n', 0, m.start(1)) + 1, 'f.py')
            elif f.endswith('.go') and not f.endswith('_test.go') and '/testdata/' not in f:
                d = os.path.dirname(f)
                if d in GO_PARTS:
                    out[f'go:{f}'] = (f, 1, 'g.py')
                elif re.match(r'^(cmd|internal)(/|$)', d):
                    out.setdefault(f'go:{"/".join(d.split("/")[:2])}', (f, 1, 'f.py'))
        for f in self.files:
            m = re.match(r'^services/([^/]+)/', f)
            if m:
                out.setdefault(f'service:{m.group(1)}', (f, 1, 'f.py'))
        return out

    @staticmethod
    def shown_by(src):
        """The inventory items one source shows."""
        kind, _, rest = src.partition(':')
        if kind == 'tf':
            root, _, addr = rest.partition('?')[0].partition('/')
            return {f'tf:{root}/{addr if addr.startswith("module.") else _tf_item(addr)}'}
        if kind == 'crd':
            k, _, field = rest.partition('#')
            return {f'crd:{k}', f'crd:{k}#' + '.'.join(field.split('.')[:2])}
        path, _, name = rest.partition('#')
        out = set()
        if kind == 'k8s':
            out.add(f'k8s:{path}#' + name.partition('?')[0])
        if kind == 'go':
            out.add(f'go:{path}')
        if path.startswith('services/'):
            out.add('service:' + path.split('/')[1])
        if re.match(r'^(cmd|internal)/', path):
            out.add('go:' + '/'.join(os.path.dirname(path).split('/')[:2]))
        if path.endswith('.proto') and name.startswith('service '):
            out.add('rpc:' + name.split()[1])
        return out
