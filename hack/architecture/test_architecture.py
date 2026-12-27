"""Shows that each rule of the drawings' check can fail: every test changes one thing and expects the finding that names it."""
import os
import random
import re
import shutil
import signal
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import drawings  # noqa: E402
import engine  # noqa: E402
import layout_check  # noqa: E402
import sources  # noqa: E402

ROOT = drawings.repo_root()
DOCS = os.path.join(ROOT, 'docs', 'architecture')


def read(path):
    with open(os.path.join(ROOT, path), encoding='utf-8') as f:
        return f.read()


class Repository(unittest.TestCase):
    """Changes to the repository: the check must name the layout line, or the file that brought something new."""

    @classmethod
    def setUpClass(cls):
        cls.drawn, cls.badges = drawings.diagrams()

    def findings(self, overlay=None, **kw):
        return drawings.check(sources.Repo(ROOT, overlay), kw.pop('docs', DOCS), drawn=self.drawn, badges=self.badges, **kw)[0]

    def changed(self, path, old, new):
        text = read(path)
        self.assertIn(old, text, f'{path} no longer holds what this test changes')
        return self.findings({path: text.replace(old, new)})

    def assertNames(self, found, *parts):
        self.assertTrue(any(all(p in f for p in parts) for f in found), f'no finding names {parts}: {found[:5]}')

    def test_the_repository_as_it_is_passes(self):
        self.assertEqual(self.findings(), [])

    def test_a_source_that_is_gone(self):
        for path, old, new in (('internal/gateway/tenant.go', ') resolveTenant(', ') lookUpTenant('), ('api/v1/nodehealth_types.go', 'json:"nodeName"', 'json:"node"'),
                               ('infra/aws/cluster/vpc.tf', 'resource "aws_vpc_endpoint" "s3"', 'resource "aws_vpc_endpoint" "storage"'),
                               ('hack/lib/gpu-ttl.sh', 'ttl_arm()', 'ttl_set()'), ('config/kueue/resourceflavor.yaml', 'name: gpu', 'name: cards')):
            with self.subTest(path):
                found = self.changed(path, old, new)
                self.assertTrue(any(re.match(r'hack/architecture/layouts/\w\.py:\d+: ', f) for f in found), found[:3])

    def test_a_file_that_is_gone(self):
        self.assertNames(self.findings({'hack/model-release/gate.py': None}), 'layouts/b.py:', 'hack/model-release/gate.py does not exist')

    def test_an_asserted_value_that_changed(self):
        for path, old, new, names in (
                ('infra/aws/cluster/vpc.tf', 'single_nat_gateway = true', 'single_nat_gateway = false', ('layouts/j.py:', 'single_nat_gateway is false')),
                ('infra/aws/cluster/vpc.tf', 'vpc_endpoint_type = "Gateway"', 'vpc_endpoint_type = "Interface"', ('layouts/j.py:', 'vpc_endpoint_type is "Interface"')),
                ('infra/aws/cluster/vpc.tf', 'gpu_single = "SPOT"', 'gpu_single = "ON_DEMAND"', ('layouts/j.py:', 'gpu_single is "ON_DEMAND"')),
                ('infra/aws/cluster/eks.tf', 'length(var.api_public_access_cidrs) > 0', 'true', ('layouts/a.py:', 'cluster_endpoint_public_access is true')),
                ('infra/aws/cluster/eks.tf', 'capacity_type = local.gpu_capacity["gpu"]', 'capacity_type = "SPOT"', ('layouts/i.py:', 'gpu.capacity_type is "SPOT"')),
                ('config/gateway/service.yaml', 'type: ClusterIP', 'type: LoadBalancer', ('layouts/a.py:', 'spec.type is LoadBalancer')),
                ('config/argocd/gateway.yaml', 'targetRevision: deploy', 'targetRevision: main', ('layouts/e.py:', 'spec.source.targetRevision is main')),
                ('config/argocd/serving.yaml', '  syncPolicy:\n', '  syncPolicy:\n    automated: {}\n', ('layouts/e.py:', 'spec.syncPolicy.automated is {}')),
                ('config/argocd/gateway.yaml', '    automated:\n', '    automated:\n      enabled: false\n', ('layouts/e.py:', 'automated.enabled is false'))):
            with self.subTest(old):
                self.assertNames(self.changed(path, old, new), *names)

    def test_something_new(self):
        kind = read('api/v1/nodehealth_types.go').replace('NodeHealth', 'NodePool')
        deployment = 'apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: engine-proxy\nspec:\n  replicas: 1\n'
        # Paths that no drawing names, or the finding would be about the drawn source instead.
        for path, text, item in (
                ('infra/aws/cluster/cache.tf', 'resource "aws_elasticache_cluster" "x" {\n  engine = "redis"\n}\n', 'tf:cluster/aws_elasticache_cluster'),
                ('infra/aws/bootstrap/second.tf', 'resource "aws_lambda_function" "second" {\n  function_name = "x"\n}\n', 'tf:bootstrap/aws_lambda_function.second'),
                ('infra/aws/cluster/mesh.tf', 'module "mesh" {\n  source = "./mesh"\n}\n', 'tf:cluster/module.mesh'),
                ('api/v1/nodepool_types.go', kind, 'crd:NodePool'),
                ('config/engine-proxy/deployment.yaml', deployment, 'k8s:config/engine-proxy/deployment.yaml#Deployment/engine-proxy'),
                ('config/edge/service.yaml', 'apiVersion: v1\nkind: Service\nmetadata:\n  name: edge\nspec:\n  type: LoadBalancer\n', 'k8s:config/edge/service.yaml#Service/edge'),
                ('config/edge/flow.yaml', 'apiVersion: v1\nkind: Service\nmetadata: {name: flow}\nspec: {type: LoadBalancer}\n', 'k8s:config/edge/flow.yaml#Service/flow'),
                ('config/edge/list.yaml', 'kind: List\nitems:\n- kind: Ingress\n  metadata: {name: listed}\n', 'k8s:config/edge/list.yaml#Ingress/listed'),
                ('config/edge/kustomization.yaml', 'kind: Kustomization\nresources:\n- https://example.com/deploy.yaml\n', 'k8s:config/edge/kustomization.yaml#remote/https://example.com/deploy.yaml'),
                ('config/edge/ingress.yaml', 'apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: edge\n', 'k8s:config/edge/ingress.yaml#Ingress/edge'),
                ('config/argocd/extra.yaml', 'apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: extra\n', 'k8s:config/argocd/extra.yaml#Application/extra'),
                ('config/engine-mtls/ca.yaml', 'apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: engine-ca\n', 'k8s:config/engine-mtls/ca.yaml#Certificate/engine-ca'),
                ('internal/gateway/newpart.go', 'package gateway\n', 'go:internal/gateway/newpart.go'),
                ('internal/newpackage/part.go', 'package newpackage\n', 'go:internal/newpackage'),
                ('cmd/newcommand/main.go', 'package main\n', 'go:cmd/newcommand'),
                ('services/console/build.gradle', '', 'service:console'),
                ('services/billing/src/main/proto/b.proto', 'service InvoiceService {\n}\n', 'rpc:InvoiceService')):
            with self.subTest(item):
                self.assertNames(self.findings({path: text}), f'{path}:', f'{item} is in no drawing', 'hack/architecture/layouts/', 'hack/architecture/ignore.txt')

    def test_a_new_object_with_the_name_of_a_drawn_one(self):
        service = 'kind: Service\nmetadata: {name: gateway, namespace: edge}\nspec: {type: LoadBalancer}\n'
        self.assertNames(self.findings({'config/edge/gateway.yaml': service}), 'k8s:config/edge/gateway.yaml#Service/gateway is in no drawing')
        text = read('config/gateway/deployment.yaml')
        twice = {'config/gateway/deployment.yaml': text + '---\nkind: Deployment\nmetadata: {name: gateway, namespace: edge}\n'}
        self.assertNames(self.findings(twice), '#Deployment/gateway@edge is in no drawing')

    def test_a_new_field_of_a_drawn_kind(self):
        old = '\tNodeName string `json:"nodeName"`\n'
        self.assertNames(self.changed('api/v1/nodehealth_types.go', old, old + '\tZone string `json:"zone"`\n'), 'crd:NodeHealth#spec.zone is in no drawing', 'layouts/h.py')

    def test_a_file_that_cannot_be_read_is_named(self):
        for path, text in (('infra/aws/cluster/odd.tf', 'resource "a" "b" {\n  c = [1\n}\n'), ('config/edge/odd.yaml', 'kind: Service\nspec: {type: LoadBalancer\n'),
                           ('api/v1/odd_types.go', 'package v1\n\nfunc init() {\n\tSchemeBuilder.Register(&Odd{}, &OddList{})\n}\n'), ('infra/aws/cluster/odd.tf.json', '{}'),
                           ('config/edge/text.yaml', 'kind: Service\nmetadata:\n  name: edge\nspec: text\n')):
            with self.subTest(path):
                found = self.findings({path: text})
                self.assertTrue(any(re.match(re.escape(path) + r':\d+: .*cannot read this', f) for f in found), found[:3])

    def test_evidence_that_is_gone(self):
        badges = {**self.badges, 'ha-path': {'state': 'LOCAL', 'path': 'x', 'evidence': ['results/none/README.md']}}
        self.assertNames(drawings.check(sources.Repo(ROOT), DOCS, drawn=self.drawn, badges=badges)[0], 'badges.json: ha-path', 'results/none/README.md')

    def test_the_ignore_list_cannot_rot(self):
        with tempfile.TemporaryDirectory() as t:
            path = os.path.join(t, 'ignore.txt')
            with open(path, 'w', encoding='utf-8') as f:
                f.write(read('hack/architecture/ignore.txt') + 'tf:cluster/aws_gone\tit was here once\ncrd:NodeHealth\tit is drawn as well\ngo:internal/bench\tshort\n')
            found = self.findings(ignore_path=path)
        self.assertNames(found, 'tf:cluster/aws_gone is not in the repository any more')
        self.assertNames(found, 'crd:NodeHealth is drawn; remove the line')
        self.assertNames(found, 'go:internal/bench has no reason')

    def test_the_committed_files(self):
        with tempfile.TemporaryDirectory() as t:
            docs = os.path.join(t, 'docs')
            shutil.copytree(DOCS, docs)
            self.assertEqual(self.findings(docs=docs), [])
            with open(os.path.join(docs, 'J-network-and-traffic.svg'), 'a', encoding='utf-8') as f:
                f.write('<!-- edited by hand -->\n')
            os.remove(os.path.join(docs, 'walkthrough', 'A-walkthrough-1-request.svg'))
            with open(os.path.join(docs, 'K-old.svg'), 'w', encoding='utf-8') as f:
                f.write('<svg/>')
            sums = os.path.join(docs, drawings.RENDERED)
            with open(sums, encoding='utf-8') as f:
                text = f.read()
            with open(sums, 'w', encoding='utf-8') as f:
                f.write(re.sub(r'^\w{64}(  B-inference|  walkthrough/A-walkthrough\.mp4)', '0' * 64 + r'\1', text, flags=re.M))
            found = self.findings(docs=docs)
        self.assertNames(found, 'J-network-and-traffic.svg is not what', 'layouts/j.py draws')
        self.assertNames(found, 'A-walkthrough-1-request.svg is not what')
        self.assertNames(found, 'K-old.svg is drawn by no layout')
        self.assertNames(found, 'B-inference-tenancy-release.png was not rendered')
        self.assertNames(found, 'A-walkthrough.mp4 was not rendered')


class Output(unittest.TestCase):
    def test_the_same_layout_gives_the_same_bytes(self):
        one, two = (drawings.outputs(drawings.diagrams()[0]) for _ in range(2))
        self.assertEqual({p: t for p, (t, _) in one.items()}, {p: t for p, (t, _) in two.items()})

    def test_no_drawing_holds_an_address_or_a_home_path(self):
        for path, (svg, _) in drawings.outputs(drawings.diagrams()[0]).items():
            text = ' '.join(re.findall(r'<text[^>]*>([^<]*)', svg))
            self.assertIsNone(re.search(r'\d+\.\d+\.\d+\.\d+|\d{12}|/home/|arn:|amazonaws', text), path)
            self.assertNotRegex(svg, r'<(image|metadata|foreignObject|script)\b|<!--')


class Layout(unittest.TestCase):
    """The layout rules, each on a drawing of two boxes and a line."""

    def diagram(self, **kw):
        d = engine.Diagram('T', 'Title', w=640, h=240, clean=True, **kw)
        d.group('g', 24, 64, 560, 160, 'Frame', 'manual: a test needs a frame')
        d.a = d.node('a', 80, 112, 'pod', ['One'], 'manual: a test needs a box', owner='g')
        d.b = d.node('b', 400, 112, 'pod', ['Two'], 'manual: a test needs a box', owner='g')
        return d

    def line(self, d, pts, **kw):
        d.edge('e', pts, 'req', 'a', 'b', 'manual: a test needs a line', **kw)
        return layout_check.check(d)

    def assertFinds(self, found, part):
        self.assertTrue(any(part in f for f in found), found)

    def test_a_good_layout_passes(self):
        d = self.diagram()
        self.assertEqual(self.line(d, [d.R(d.a), d.L(d.b)], label='asks', label_at=(264, 128)), [])

    def test_text(self):
        d = self.diagram()
        d.text(80, 80, 'On the label')
        d.text(560, 100, 'Over the edge', owner='g')
        d.text(-20, 20, 'Outside')
        d.node('c', 240, 112, 'pod', ['Three'], '', owner='g')
        found = self.line(d, [d.R(d.a), d.L(d.b)], label='through the line', label_at=(180, 141))
        for part in ('text outside the canvas', 'text crosses the border of g', 'runs through text', 'runs through icon c'):
            self.assertFinds(found, part)
        d.text(40, 85, 'Frame')
        self.assertFinds(layout_check.check(d), 'text overlaps text')

    def test_lines(self):
        d = self.diagram()
        self.assertFinds(self.line(d, [d.R(d.a), (400, 160)]), 'diagonal')
        d = self.diagram()
        self.assertFinds(self.line(d, [d.R(d.a), (300, 136)]), 'does not meet b')
        d = self.diagram()
        self.assertFinds(self.line(d, [d.R(d.a), (200, 136), (200, 96), (300, 96), (300, 136), d.L(d.b)]), '4 bends')
        d = self.diagram()
        d.edge('f', [(256, 64), (256, 224)], 'req', 'g', 'g', 'manual: a test needs a line')
        self.assertFinds(self.line(d, [d.R(d.a), d.L(d.b)]), 'crossing f x e')

    def test_labels(self):
        for label, part in (('42 requests', 'number in a label'), ('one two three four five six', 'longer than 5 words'), ('It works.', 'sentence punctuation'),
                            ('zero downtime', 'claim'), ('runs in production', 'claim')):
            d = self.diagram()
            d.text(280, 40, label)
            self.assertFinds(layout_check.check(d), part)
        d = self.diagram()
        d.text(280, 40, 'TCP 443')
        self.assertFinds(layout_check.check(d), 'number in a label')
        d.ports = True
        self.assertEqual(layout_check.check(d), [])

    def test_marks(self):
        d = self.diagram()
        d.step(1, 300, 160)
        self.assertEqual(d.marks, [])
        d.clean = False
        d.step(1, 300, 160)
        d.clean = True
        self.assertFinds(layout_check.check(d), 'the clean form holds a step')
        d.clean = False
        self.assertFinds(layout_check.check(d), 'step 1 is in the drawing or in the legend but not in both')

    def test_a_box_without_a_source(self):
        d = self.diagram()
        d.node('c', 240, 112, 'pod', ['Three'], None, owner='g')
        found = drawings.check_sources(sources.Repo(ROOT), [('t', d)], {})[0]
        self.assertFinds(found, 'names no source')


class Readers(unittest.TestCase):
    def test_terraform(self):
        body = sources._Hcl('''
# a "comment" with { braces
resource "aws_x" "y" { # trailing
  a = "text # not a comment ${join(",", ["}"])}"
  b = merge({ one = 1 }, # why
    var.more)
  c = { for k in var.l : k => 1 }
  /* block } */
  d = {
    # not cost for the reader
    "quoted/key" = true
    e = 2
  }
  nested { z = [1,
    2] }
  text = <<-EOT
    } not the end
  EOT
}
''').body()['resource.aws_x.y']
        self.assertEqual(body['a'], '"text # not a comment ${join(",", ["}"])}"')
        self.assertEqual(body['b'], 'merge({ one = 1 }, var.more)')
        self.assertEqual(body['d'], {'quoted/key': 'true', 'e': '2'})
        self.assertEqual(body['nested']['z'], '[1, 2]')
        self.assertTrue(body['c'].startswith('{ for k'))

    def test_terraform_that_is_not_understood(self):
        for text, line in (('x = "a', 1), ('a {\n  b = [1,\n}\n', 3), ('a {\n  b = 1\n', 1), ('}\n', 1), ('x = <<EOT\nno end\n', 1), ('/* no end', 1), ('a {\n  = 1\n}', 2),
                           ('x = "${a', 1), ('x =\n', 1), ('x', 1), ('a "b" c', 1), ('x = 1\nx = 2', 2), ('a {} b {}', 1), ('x = y {\n}', 1), ('x = "\\', 1)):
            with self.subTest(text), self.assertRaises(sources.Unreadable) as e:
                sources._Hcl(text).body()
            self.assertEqual(e.exception.line, line, text)
        for text in ('x = 1 # comment', 'x = 1 // comment', '# only', 'a {} # c', ''):
            sources._Hcl(text).body()
        self.assertEqual(sources._Hcl('x = 1 # comment').body(), {'x': '1'})

    def test_yaml_that_is_not_understood(self):
        for text, line in (('a: {b: 1', 1), ('a: [1, 2\nb: 2\n', 2), ('a: "x\n', 1), ('a: !tag b', 1), ('a: *none', 1), ('? a\n: b', 1), ('a: b: c', 1), ('a: 1\n   b: 2', 2),
                           ('a: 1\na: 2', 2), ('\ta: 1', 1), ('- 1\nb: 2', 2), ('a: {b: 1} c', 1), ('%YAML 1.2\n', 1), ('--- a: 1', 1), ('<<: {a: 1}', 1), ('- {<<: {kind: Deployment}}', 1), ('a: 1\nb: {<<: {c: 1}}', 2), ('a: |\n    x\n  y', 3), ('a: "\\q"', 1),
                           ('ok: 1\n---\na: [', 3)):
            with self.subTest(text), self.assertRaises(sources.Unreadable) as e:
                sources.yaml_docs(text)
            self.assertEqual(e.exception.line, line, text)

    def test_yaml_forms(self):
        def one(text):
            return sources.yaml_docs(text)[0][1]
        self.assertEqual(one('spec: {type: LoadBalancer, ports: [{port: 80}, {port: 81}], "k": \'a: b\', e: , u: http://x/y}'),
                         {'spec': {'type': 'LoadBalancer', 'ports': [{'port': '80'}, {'port': '81'}], 'k': 'a: b', 'e': '', 'u': 'http://x/y'}})
        self.assertEqual(one('a: [1,\n  2, # why\n  3]\nb: "two\n  rows"\nc: plain\n  text # end\nd: &x {e: 1}\nf: *x\n'),
                         {'a': ['1', '2', '3'], 'b': 'two rows', 'c': 'plain text', 'd': {'e': '1'}, 'f': {'e': '1'}})
        self.assertEqual(one('- - 1\n  - a: 2\n    b: 3\n-\n  c: 4\n'), [['1', {'a': '2', 'b': '3'}], {'c': '4'}])
        self.assertEqual(one('a: |-\n  k: v\n    in\nb: 1'), {'a': 'k: v\n  in', 'b': '1'})

    def test_every_file_cut_anywhere_ends_in_an_answer_or_an_error(self):
        """Each Terraform file and manifest, whole and cut at random places: never a hang and never another exception."""
        def late(*_):
            raise AssertionError('the reader hangs')
        repo, rnd = sources.Repo(ROOT), random.Random(1)
        files = [f for f in repo.files if f.endswith('.tf') or (f.endswith(('.yaml', '.yml')) and f.startswith(('config/', 'services/')))]
        self.assertGreater(len(files), 100)
        before = signal.signal(signal.SIGALRM, late)
        try:
            for f in files:
                text = repo.read(f)
                read = (lambda t: sources._Hcl(t).body()) if f.endswith('.tf') else sources.yaml_docs.__wrapped__
                big = len(text) > 200000
                signal.alarm(60)
                read(text)
                for at in [rnd.randrange(len(text) + 1) for _ in range(1 if big else 25)]:
                    noise = rnd.choice(['', '', '{', '[', '"', "'", '#', ': ', '&a '])
                    signal.alarm(60)
                    try:
                        read(text[:at] + noise)
                    except sources.Unreadable as e:
                        self.assertGreaterEqual(e.line, 1)
        finally:
            signal.alarm(0)
            signal.signal(signal.SIGALRM, before)

    def test_yaml(self):
        docs = sources.yaml_docs('# first\nkind: A # why\nmetadata: {name: x}\n---\nkind: "B"\nmetadata:\n  name: y\nspec:\n  text: |\n    kind: C\n  ports:\n  - name: http\n    port: 80\n  - port: 81\n')
        self.assertEqual([d['kind'] for _, d in docs], ['A', 'B'])
        self.assertEqual(docs[1][1]['spec']['ports'], [{'name': 'http', 'port': '80'}, {'port': '81'}])
        self.assertEqual(docs[1][1]['metadata'], {'name': 'y'})


if __name__ == '__main__':
    unittest.main()
