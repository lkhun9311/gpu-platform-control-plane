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


# ---------- Terraform
class _Hcl:
    """Enough of HCL to read blocks, their arguments and object literals; every other value is kept as its text."""

    def __init__(self, text):
        self.s, self.i = text, 0

    def line(self, at):
        return self.s.count('\n', 0, at) + 1

    def skip(self, newlines=True):
        s = self.s
        while self.i < len(s):
            c = s[self.i]
            if c in ' \t\r,' or (c == '\n' and newlines):
                self.i += 1
            elif c == '#' or s.startswith('//', self.i):
                self.i = s.find('\n', self.i) if '\n' in s[self.i:] else len(s)
            elif s.startswith('/*', self.i):
                self.i = s.index('*/', self.i) + 2
            else:
                break

    def string(self):
        """Moves past a quoted string whose interpolations may hold strings themselves."""
        s, start = self.s, self.i
        self.i += 1
        while s[self.i] != '"':
            if s[self.i] == '\\':
                self.i += 2
            elif s.startswith(('${', '%{'), self.i) and s[self.i - 1] != s[self.i]:
                self.i += 2
                depth = 1
                while depth:
                    if s[self.i] == '"':
                        self.string()
                        continue
                    depth += {'{': 1, '}': -1}.get(s[self.i], 0)
                    self.i += 1
            else:
                self.i += 1
        self.i += 1
        return s[start:self.i]

    def expression(self):
        """The text of a value up to the end of its line, without comments and with single spaces."""
        s, out, depth = self.s, [], 0
        while self.i < len(s):
            c = s[self.i]
            if c == '"':
                out.append(self.string())
                continue
            m = re.compile(r'<<[-~]?(\w+)\n').match(s, self.i)
            if m:
                end = re.compile(r'^\s*' + m.group(1) + r'\s*$', re.M).search(s, m.end())
                out.append(s[self.i:end.end()])
                self.i = end.end()
                continue
            if c == '#' or s.startswith('//', self.i):
                self.i = s.find('\n', self.i)
                continue
            if c in '([{':
                depth += 1
            elif c in ')]}':
                if depth == 0:
                    break
                depth -= 1
            elif depth == 0 and c in '\n,':
                break
            out.append(c)
            self.i += 1
        return re.sub(r'\s+', ' ', ''.join(out)).strip()

    def body(self):
        out = {}
        while True:
            self.skip()
            if self.i >= len(self.s) or self.s[self.i] == '}':
                self.i += 1
                return out
            at = self.i
            m = re.compile(r'[\w.\-/]+|\([^)]*\)').match(self.s, self.i)
            if m:
                key, self.i = m.group(0), m.end()
            elif self.s[self.i] == '"':
                key = self.string().strip('"')
            else:
                raise ValueError(f'line {self.line(at)}: cannot read {self.s[at:at + 20]!r}')
            labels = []
            while True:
                self.skip(newlines=False)
                if self.s[self.i] != '"':
                    break
                labels.append(self.string().strip('"'))
            c = self.s[self.i]
            if c in '=:' and not self.s.startswith('==', self.i):
                self.i += 1
                self.skip(newlines=False)
                if self.s[self.i] == '{' and not re.compile(r'\{\s*(#[^\n]*\n\s*)*for\b').match(self.s, self.i):
                    self.i += 1
                    value = self.body()
                else:
                    value = self.expression()
                out[key] = value
            elif c == '{':
                self.i += 1
                name = '.'.join([key] + labels)
                block = self.body()
                block['@line'] = str(self.line(at))
                n = 1
                while name in out:
                    n += 1
                    name = '.'.join([key] + labels) + f'[{n}]'
                out[name] = block
            else:
                raise ValueError(f'line {self.line(at)}: cannot read {self.s[at:at + 20]!r}')


# ---------- YAML
def _scalar(s):
    s = re.sub(r'\s+#.*$', '', s.strip())
    return s[1:-1] if len(s) > 1 and s[0] == s[-1] and s[0] in '"\'' else s


@functools.lru_cache(maxsize=None)
def yaml_docs(text):
    """The documents of a manifest as (first line, nested dicts and lists); flow collections and block scalars stay text."""
    docs, start, lines = [], 1, text.split('\n')
    chunk = []
    for n, ln in enumerate(lines + ['---'], 1):
        if ln.startswith('---'):
            rows = [(i, r) for i, r in chunk if r.strip() and not r.lstrip().startswith('#')]
            if rows:
                docs.append((start, _yaml_block(rows, 0, len(rows[0][1]) - len(rows[0][1].lstrip()))[0]))
            chunk, start = [], n + 1
        else:
            chunk.append((n, ln.rstrip()))
    return docs


def _ind(s):
    return len(s) - len(s.lstrip())


def _yaml_block(rows, i, ind):
    out = None
    while i < len(rows):
        s = rows[i][1]
        k = _ind(s)
        if k < ind:
            break
        body = s.strip()
        if k > ind:
            # The continuation of a long plain scalar.
            i += 1
            continue
        if body.startswith('- ') or body == '-':
            out = [] if out is None else out
            if not isinstance(out, list):
                break
            rest = body[2:].strip()
            if re.match(r'^("[^"]*"|[\w./\-$]+):(\s|$)', rest):
                inner = ind + len(body) - len(body[1:].lstrip())
                rows[i] = (rows[i][0], ' ' * inner + rest)
                val, i = _yaml_block(rows, i, inner)
            else:
                val, i = _scalar(rest), i + 1
            out.append(val)
            continue
        m = re.match(r'^("[^"]*"|\'[^\']*\'|[^\s:{\["\'][^:]*?):(\s+(.*))?$', body)
        if not m or isinstance(out, list):
            i += 1
            if isinstance(out, list):
                break
            continue
        out = {} if out is None else out
        key, val = _scalar(m.group(1)), (m.group(3) or '').strip()
        i += 1
        if re.match(r'^[|>][-+\d]*(\s+#.*)?$', val):
            while i < len(rows) and _ind(rows[i][1]) > ind:
                i += 1
            out[key] = val
        elif val and not val.startswith('#'):
            out[key] = _scalar(re.sub(r'^&\w+\s+', '', val))
        elif i < len(rows) and (_ind(rows[i][1]) > ind or (_ind(rows[i][1]) == ind and rows[i][1].lstrip().startswith('- '))):
            out[key], i = _yaml_block(rows, i, _ind(rows[i][1]))
        else:
            out[key] = ''
    return out, i


class Repo:
    def __init__(self, root, overlay=None):
        """overlay replaces files by path, or removes them where its text is None; the tests change the repository with it."""
        self.root, self.overlay = root, overlay or {}
        self._cache = {}
        p = subprocess.run(['git', '-C', root, 'ls-files', '-co', '--exclude-standard'], capture_output=True, text=True, check=True)
        have = {f for f in p.stdout.split('\n') if f and os.path.exists(os.path.join(root, f))}
        self.files = sorted((have | set(self.overlay)) - {f for f, text in self.overlay.items() if text is None})

    def read(self, path):
        if path in self.overlay:
            return self.overlay[path]
        with open(os.path.join(self.root, path), encoding='utf-8') as f:
            return f.read()

    def _memo(self, key, make):
        if key not in self._cache:
            self._cache[key] = make()
        return self._cache[key]

    # ---------- indexes
    def terraform(self, root):
        def make():
            out = {}
            for f in self.files:
                if os.path.dirname(f) == f'infra/aws/{root}' and f.endswith('.tf'):
                    try:
                        body = _Hcl(self.read(f)).body()
                    except (ValueError, IndexError) as e:
                        raise ValueError(f'{f}: this reader cannot parse the file: {e}') from e
                    for k, v in body.items():
                        kind, _, name = k.partition('.')
                        if kind == 'resource':
                            out[name] = (f, v)
                        elif kind == 'variable':
                            out['var.' + name] = (f, v)
                        elif kind in ('module', 'data', 'output'):
                            out[k] = (f, v)
                        elif k.startswith('locals'):
                            out.update({'local.' + n: (f, x) for n, x in v.items() if n != '@line'})
            return out
        return self._memo(('tf', root), make)

    def manifests(self, path):
        return self._memo(('k8s', path), lambda: yaml_docs(self.read(path)))

    def go(self, path):
        def make():
            text, out = self.read(path), {}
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
                    text = self.read(f)
                    for m in re.finditer(r'^type (\w+) struct \{\n(.*?)^\}', text, re.M | re.S):
                        at = text.count('\n', 0, m.start()) + 1
                        fields = {}
                        for n, ln in enumerate(m.group(2).split('\n')):
                            q = re.match(r'^\t\w+\s+([\w.*\[\]]+)\s+`json:"(\w+)', ln)
                            if q:
                                fields[q.group(2)] = (q.group(1).replace('[]', '').lstrip('*'), at + 1 + n)
                        structs[m.group(1)] = fields
                        if re.search(r'^\tmetav1\.TypeMeta', m.group(2), re.M) and 'spec' in fields:
                            kinds[m.group(1)] = (f, at)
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
            return None if name and name in self.read(path) else f'{path} does not say {name!r}'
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
            if top in ('config', 'services') and f.endswith(('.yaml', '.yml')) and '/src/' not in f:
                for line, doc in self.manifests(f):
                    if not isinstance(doc, dict):
                        continue
                    kind, meta = doc.get('kind', ''), doc.get('metadata') or {}
                    name = meta.get('name', '') if isinstance(meta, dict) else ''
                    if kind in WORKLOADS:
                        out.setdefault(f'k8s:{kind}/{name}', (f, line, 'a.py'))
                    elif kind == 'Application':
                        out.setdefault(f'k8s:{kind}/{name}', (f, line, 'e.py'))
                    elif kind in ('ValidatingAdmissionPolicy', 'Certificate', 'Issuer', 'ClusterIssuer', 'CertificateRequest'):
                        out.setdefault(f'k8s:{kind}/{name}', (f, line, 'b.py'))
                    elif kind in EXPOSURES or (kind == 'Service' and (doc.get('spec') or {}).get('type') in ('LoadBalancer', 'NodePort')):
                        out.setdefault(f'k8s:{kind}/{name}', (f, line, 'j.py'))
            elif top == 'services' and f.endswith('.proto'):
                for m in re.finditer(r'^service (\w+)', self.read(f), re.M):
                    out[f'rpc:{m.group(1)}'] = (f, self.read(f).count('\n', 0, m.start()) + 1, 'f.py')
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
            out.add('k8s:' + name.partition('?')[0])
        if kind == 'go':
            out.add(f'go:{path}')
        if path.startswith('services/'):
            out.add('service:' + path.split('/')[1])
        if re.match(r'^(cmd|internal)/', path):
            out.add('go:' + '/'.join(os.path.dirname(path).split('/')[:2]))
        if path.endswith('.proto') and name.startswith('service '):
            out.add('rpc:' + name.split()[1])
        return out
