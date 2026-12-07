"""The client side of hack/sglang-51541/state.sh: it sends every request of one cycle to the prefill and the decode server, as SGLang's PD load balancer does.

    workload.py smoke  OUT MODEL
    workload.py e2e    OUT MODEL --pool N
    workload.py ref    OUT MODEL --b-from OUT_OF_THE_E2E_PHASE
    workload.py refsmoke OUT MODEL --prompt natural|natural-prefix     step 0c's or 0d's smoke: A's and B's prose prompts on a reference pair, stopped at EOS
    workload.py perf   OUT MODEL

A PD request goes to both servers at once with the same bootstrap room; the prefill server computes the prompt and sends its KV to the decode server, which answers.
That is all the load balancer does for one request, so the client does it itself and no router process shares the one GPU.
The servers run with --skip-tokenizer-init, so requests carry token ids and answers carry output_ids; the tokenizer here only turns fixed text into ids.
Every request is greedy (temperature 0); run 4's prompts set ignore_eos, so each answer has exactly max_new_tokens tokens.
Step 0c's A, B and references stop at EOS instead, since ignore_eos ran 0b's A past its EOS into a run of BOS tokens; its fillers keep ignore_eos.
Step 0d is step 0c with B cut from A's own prompt at its third paragraph (the natural-prefix prompt set).
It records and does not judge: hack/sglang-51541/verdict.py reads what it writes.
"""

import argparse
import http.client
import json
import os
import random
import sys
import threading
import time

HOST = "127.0.0.1"
PREFILL_PORT = 30000
DECODE_PORT = 30001
BOOTSTRAP_PORT = 8998
BOS = 0
TIMEOUT_S = 300

# The E2E workload of the brief: A, then fillers that reuse the slots A's window freed, then B = P + the first 300 tokens of A.
P_LEN = 64
A_NEW = 400
B_FROM_A = 300
B_NEW = 64
FILLER_LEN = 64
FILLER_NEW = 300
FILLER_CONCURRENCY = 8
# A pool far larger than requested would otherwise take more fillers than the cycle has time for; the pool check still shows the bug then.
FILLER_MAX = 48

# The perf workload: conversations that share one system prefix, several turns each, every answer longer than the 128-token window.
PERF_SEED = 51541
PERF_CONVERSATIONS = 24
PERF_TURNS = 3
PERF_SYSTEM_LEN = 256
PERF_USER_LEN = 32
PERF_NEW = 160
PERF_CONCURRENCY = 6
WARMUP_SEED = 7
WARMUP_CONVERSATIONS = 2

# Plain text the prompts are cut from; it only has to tokenize the same way every time.
TEXT = [
    "The quarterly report lists revenue by region, with a separate table for each product line.",
    "Section two describes the method used to measure throughput on the assembly floor.",
    "Each invoice carries a date, a customer number, an amount and the terms of payment.",
    "The committee met on Tuesday and agreed to publish the minutes by the end of the week.",
    "A footnote explains that the figures for March were revised after the audit.",
    "The appendix contains the full questionnaire and the instructions given to each interviewer.",
    "Shipping costs rose in the second half of the year because fuel prices went up.",
    "The library catalogue records the author, the title, the edition and the shelf mark.",
    "In the third chapter the author compares two ways of storing grain over the winter.",
    "The form must be signed by the applicant and returned within thirty days.",
    "A table on page four shows the number of students enrolled in each course since 2019.",
    "The engineer noted that the bridge bearings were replaced during the spring inspection.",
    "Weather records from the coastal station show a steady increase in average rainfall.",
    "The contract names the supplier, the delivery schedule and the penalty for late delivery.",
    "Patients were asked to rate their pain on a scale from zero to ten before and after treatment.",
    "The museum guide lists the opening hours, the ticket prices and the rooms closed for repair.",
    "A map of the old town marks the market square, the church and the river crossing.",
    "The recipe calls for two cups of flour, one egg, a pinch of salt and a little milk.",
    "Minutes of the previous meeting were read aloud and approved without changes.",
    "The survey found that most households use public transport at least twice a week.",
]


# Step 0c's A and B: English prose, then B adds a question, both rendered with the model's own chat template and encoded by its tokenizer.
# B = run 4's P + the first 300 tokens of A gave B a prompt that held A's EOS and 297 BOS tokens, since A ended its answer at its fourth token and ignore_eos ran it on.
# B now shares A's prompt instead of A's answer, so the decode radix cache still matches B across the slots A's window freed.
# Step 0c stops A, B and the references at EOS, so A's answer may be one token long.
# B is therefore the first two of A's three paragraphs and the question, and A's prompt runs more than WINDOW tokens past what B shares.
# Then every slot B shares is freed by the time A finishes, however short A's answer is.
NATURAL_B_PARAGRAPHS = 2
NATURAL_PROSE = """The town of Alder Creek grew up around a mill that was built beside the river in the early part of the last century. For many years the mill ground wheat for the farms in the valley, and the families who worked there lived in small wooden houses along the two streets that ran down to the water. Each spring the river rose with snowmelt from the hills, and the miller kept a record of how high it came, marking the level on a post beside the door.

When the railway arrived, the town changed quickly. A station was built at the top of the hill, a hotel opened across the road from it, and the main street filled with shops that sold tools, cloth and tinned food to people who had come to work on the new line. The mill no longer had to send its flour downriver by boat, and within ten years it had doubled the number of people it employed. The school added a second room, and a doctor moved into the house next to the church.

The good years did not last. A long drought dried out the wheat fields, the price of grain fell, and the railway company moved its repair yard to a larger town further east. The hotel closed first, then most of the shops on the main street. By the time the mill shut its doors, fewer than three hundred people still lived in Alder Creek, and many of the houses by the river stood empty. Today the old mill has been turned into a small museum, and visitors can still see the post where the miller marked the floods, with the highest mark cut nearly as tall as a man. A small sign beside it explains that the water reached that line in the spring of the year the station opened."""
NATURAL_QUESTION = "Question: Why did the railway help the mill, and what finally caused the town to shrink? Answer in two sentences."
# The sliding window of every Unlimited-OCR layer, which decides which of A's slots the decode server has freed by the time B arrives.
WINDOW = 128
DECODE_TEXT_N = 32

# Step 0d's B: step 0c's smoke (runs/2026-11-22-131546) answered B's reference with EOS at its first token, while A on the same pair ran to its 400-token cap.
# The owner chose one more text-only try, with B built from A's working format: A's first two paragraphs, A's exact chat template, and no question after them.
# B is cut where A's third paragraph begins, so it keeps A's ".\n\n" token (id 339) and its ids are exactly A's first 204.
# Cut before the blank line, B would end in the bare period (id 16) where A has the period with the blank line, and the two would share 203 tokens, not all of B.
# The template and B's ids are recorded here, computed offline with the model's tokenizer.json at 8249d20b, and the client refuses to send a B that is not them.
PROMPT_SETS = ("run4", "natural", "natural-prefix")
PREFIX_B_TEXT = "\n\n".join(NATURAL_PROSE.split("\n\n")[:NATURAL_B_PARAGRAPHS]) + "\n\n"
# chat_template.jinja of baidu/Unlimited-OCR at 8249d20b, 529 bytes, sha256 690dcec206a691b4876d70db7092b6b0ae14cb8b51396e4c89a25b777f5a6830.
# A user turn renders as its text alone, with no role marker and no generation prompt.
UOCR_CHAT_TEMPLATE = """{%- for message in messages %}
    {%- if message['content'] is string %}
        {{- message['content'] }}
    {%- else %}
        {%- for content in message['content'] | selectattr('type', 'equalto', 'image') %}
            {{- '<image>' }}
        {%- endfor %}
        {%- for content in message['content'] | selectattr('type', 'equalto', 'text') %}
            {{- content['text'] }}
        {%- endfor %}
    {%- endif %}
    {%- if message['role'] == 'assistant' %}
        {{- eos_token }}
    {%- endif %}
{%- endfor %}
"""
UOCR_TOKENIZER_SHA256 = "a02f8fd5228c90256bb4f6554c34a579d48f909e5beb232dc4afad870b55a8b4"
# BOS (0), then the two paragraphs as tokenizer.json at 8249d20b encodes them (tokenizers 0.23.3), ending in ".\n\n" (339).
B0D_IDS = [0, 671, 6949, 294, 334, 14929, 23859, 15021, 890, 2448, 260, 2607, 396, 515, 7379, 24570, 270, 12334, 295, 270, 3808, 892, 294, 270, 2336, 6683, 16, 1884, 1623, 1737, 270, 2607, 4682, 25339, 362, 270, 31914, 295, 270, 30795, 14, 305, 270, 8348, 995, 7911, 1031, 11385, 295, 2395, 26166, 16196, 3758, 270, 1234, 18814, 396, 11693, 1910, 304, 270, 2237, 16, 8829, 9623, 270, 12334, 16205, 418, 12494, 79, 3805, 538, 270, 30835, 14, 305, 270, 2607, 264, 9026, 260, 3676, 294, 1192, 1669, 436, 4127, 14, 37255, 270, 2192, 377, 260, 2411, 24570, 270, 5823, 339, 4823, 270, 34229, 13721, 14, 270, 6949, 7956, 6889, 16, 334, 9466, 515, 7379, 509, 270, 2656, 294, 270, 25131, 14, 260, 16161, 10725, 3881, 270, 6337, 538, 436, 14, 305, 270, 1840, 12505, 11300, 418, 29882, 396, 7340, 6704, 14, 29642, 305, 259, 25812, 3344, 304, 1482, 995, 936, 2822, 304, 1116, 377, 270, 1017, 2562, 16, 455, 2607, 1119, 5827, 936, 304, 8481, 1009, 16668, 1910, 43231, 513, 17212, 14, 305, 2549, 5147, 1737, 436, 936, 43219, 270, 1167, 294, 1482, 436, 13631, 16, 455, 2662, 5144, 260, 1957, 4772, 14, 305, 260, 10817, 8599, 1055, 270, 4200, 2894, 304, 270, 8638, 339]


def sha256_of(path):
    import hashlib

    with open(path, "rb") as fh:
        return hashlib.sha256(fh.read()).hexdigest()


def natural_prompts(model_dir, tok, prompt_set="natural", check=True):
    """A's and B's token ids from the model's chat template and tokenizer, and where B's prompt sits against A's freed slots.

    Step 0d's prompt set (natural-prefix) is held to the recorded template, tokenizer and B ids unless CHECK is off, which only the offline test uses to derive its fake tokenizer's ids.
    """
    import jinja2

    if prompt_set not in ("natural", "natural-prefix"):
        raise SystemExit(f"the prompt set {prompt_set} has no prose prompts")
    with open(os.path.join(model_dir, "chat_template.jinja")) as fh:
        src = fh.read()
    tpl = jinja2.Template(src)
    with open(os.path.join(model_dir, "tokenizer_config.json")) as fh:
        cfg = json.load(fh)

    def render(template, text):
        s = template.render(messages=[{"role": "user", "content": text}], bos_token=cfg["bos_token"], eos_token=cfg["eos_token"])
        # The tokenizer adds BOS itself (add_bos_token), as SGLang's chat path encodes a rendered template.
        return s, tok.encode(s, add_special_tokens=True).ids

    _, a = render(tpl, NATURAL_PROSE)
    if prompt_set == "natural-prefix":
        rendered_b, b = render(tpl, PREFIX_B_TEXT)
    else:
        rendered_b, b = render(tpl, "\n\n".join(NATURAL_PROSE.split("\n\n")[:NATURAL_B_PARAGRAPHS]) + "\n\n" + NATURAL_QUESTION)
    tok_sha = sha256_of(os.path.join(model_dir, "tokenizer.json"))
    if prompt_set == "natural-prefix" and check:
        # Refused before any request is sent, so a run whose B is not the recorded one costs a cycle and judges nothing.
        why = []
        if src != UOCR_CHAT_TEMPLATE:
            why.append(f"the model's chat_template.jinja (sha256 {sha256_of(os.path.join(model_dir, 'chat_template.jinja'))}) is not the recorded template")
        if tok_sha != UOCR_TOKENIZER_SHA256:
            why.append(f"the model's tokenizer.json is {tok_sha}, not the recorded {UOCR_TOKENIZER_SHA256}")
        if b != B0D_IDS:
            d = next((i for i, (x, y) in enumerate(zip(b, B0D_IDS)) if x != y), min(len(b), len(B0D_IDS)))
            why.append(f"B is {len(b)} ids and the recorded B {len(B0D_IDS)}, first differing at {d}")
        if why:
            raise SystemExit("REFUSED step 0d's prompts: " + "; ".join(why))
    shared = next((i for i, (x, y) in enumerate(zip(a, b)) if x != y), min(len(a), len(b)))
    # A's row is its prompt and its answer; at interval 1 only its last WINDOW slots are still live when A finishes.
    # The shape takes the shortest answer A can give, one token, so what it reports holds whatever A says.
    row = len(a) + 1
    freed_end = row - WINDOW
    window_start = len(b) - WINDOW
    shape = {"a_len": len(a), "b_len": len(b), "shared": shared, "a_row": row, "freed_end": freed_end, "b_window_start": window_start,
             "freed_cached_in_b_window": max(0, min(shared, freed_end) - max(window_start, 0)),
             "bos_first": bool(a) and a[0] == tok.token_to_id(cfg["bos_token"]), "b_text": rendered_b}
    if prompt_set == "natural-prefix":
        # What the verdict holds step 0d to: B's ids are the recorded ones and a prefix of A's.
        shape |= {"prompt_set": prompt_set, "b_ids_recorded": check and b == B0D_IDS, "tokenizer_sha256": tok_sha,
                  "template_sha256": sha256_of(os.path.join(model_dir, "chat_template.jinja"))}
        print(f"step 0d's B: {len(b)} ids {json.dumps(b)}; the template rendered it as {json.dumps(rendered_b[-40:])} at its end")
    return a, b, shape


def tokenizer(model_dir):
    from tokenizers import Tokenizer

    return Tokenizer.from_file(os.path.join(model_dir, "tokenizer.json"))


def ids_of(tok, text):
    return tok.encode(text, add_special_tokens=False).ids


def exact(tok, rng, head, n, bos):
    """N token ids: an optional BOS, the head text, then sentences drawn by RNG until long enough, cut to N."""
    out = [BOS] if bos else []
    out += ids_of(tok, head)
    while len(out) < n:
        out += ids_of(tok, " " + TEXT[rng.randrange(len(TEXT))])
    return out[:n]


def post(port, payload, stream=False):
    """One POST /generate; for a stream, every chunk with the time it arrived, else the one answer."""
    conn = http.client.HTTPConnection(HOST, port, timeout=TIMEOUT_S)
    conn.request("POST", "/generate", body=json.dumps(payload), headers={"Content-Type": "application/json"})
    resp = conn.getresponse()
    if resp.status != 200:
        body = resp.read().decode(errors="replace")[:2000]
        conn.close()
        raise RuntimeError(f"port {port} answered HTTP {resp.status}: {body}")
    if not stream:
        body = json.loads(resp.read())
        conn.close()
        return body
    chunks = []
    while True:
        line = resp.readline()
        if not line:
            break
        line = line.strip()
        if not line.startswith(b"data:"):
            continue
        data = line[5:].strip()
        if data == b"[DONE]":
            break
        chunks.append((time.time(), json.loads(data)))
    conn.close()
    return chunks


class Rooms:
    """Bootstrap rooms, unique within a server's life, from a seed so a run can be read back."""

    def __init__(self, seed):
        self.rng = random.Random(seed)
        self.lock = threading.Lock()

    def next(self):
        with self.lock:
            return self.rng.getrandbits(62)


def pd(rooms, ids, new, *, logprob=False, stream=False, ignore_eos=True):
    """One PD request; the record holds both answers, the timings and the output ids."""
    room = rooms.next()
    payload = {
        "input_ids": ids,
        "sampling_params": {"temperature": 0, "max_new_tokens": new, "ignore_eos": ignore_eos},
        "bootstrap_host": HOST,
        "bootstrap_port": BOOTSTRAP_PORT,
        "bootstrap_room": room,
        "return_logprob": logprob,
    }
    rec = {"room": room, "prompt_len": len(ids), "max_new_tokens": new}
    box = {}

    def prefill():
        try:
            box["prefill"] = post(PREFILL_PORT, dict(payload, stream=False))
        except Exception as e:  # noqa: BLE001
            box["prefill_error"] = f"{type(e).__name__}: {e}"

    t = threading.Thread(target=prefill)
    t0 = time.time()
    t.start()
    try:
        dec = post(DECODE_PORT, dict(payload, stream=stream), stream=stream)
    except Exception as e:  # noqa: BLE001
        dec = None
        rec["decode_error"] = f"{type(e).__name__}: {e}"
    t.join(TIMEOUT_S)
    rec["t_send"] = t0
    rec["t_done"] = time.time()
    p = box.get("prefill")
    rec["prefill_error"] = box.get("prefill_error")
    rec["prefill_cached_tokens"] = (p or {}).get("meta_info", {}).get("cached_tokens") if isinstance(p, dict) else None
    if dec is None:
        return rec
    if stream:
        rec.update(stream_record(dec, t0))
        final = dec[-1][1] if dec else {}
    else:
        final = dec
        rec["output_ids"] = final.get("output_ids")
    meta = final.get("meta_info", {}) if isinstance(final, dict) else {}
    rec["cached_tokens"] = meta.get("cached_tokens")
    rec["cached_tokens_details"] = meta.get("cached_tokens_details")
    rec["completion_tokens"] = meta.get("completion_tokens")
    rec["prompt_tokens"] = meta.get("prompt_tokens")
    rec["finish_reason"] = meta.get("finish_reason")
    if logprob:
        lp = meta.get("output_token_logprobs") or []
        rec["output_logprobs"] = [x[0] for x in lp]
        rec["logprob_ids"] = [x[1] for x in lp]
    return rec


def n_out(rec):
    """How many tokens an answer has, from its ids or, failing those, from SGLang's own count."""
    ids = rec.get("output_ids")
    return len(ids) if ids else (rec.get("completion_tokens") or 0)


def stream_record(chunks, t0):
    """TTFT, TPOT and the output ids from the chunks, whichever way SGLang streams output_ids."""
    times = [t for t, c in chunks if (c.get("meta_info") or {}).get("completion_tokens", 0) > 0]
    n = (chunks[-1][1].get("meta_info") or {}).get("completion_tokens", 0) if chunks else 0
    lists = [c.get("output_ids") or [] for _, c in chunks]
    # Cumulative chunks end with the whole answer; incremental ones add up to it.
    if lists and len(lists[-1]) == n:
        ids = lists[-1]
    else:
        ids = [x for part in lists for x in part]
    rec = {"output_ids": ids if len(ids) == n else None, "stream_ids_mismatch": len(ids) != n}
    if times:
        rec["ttft_s"] = times[0] - t0
        rec["tpot_s"] = (times[-1] - times[0]) / (n - 1) if n > 1 else None
    return rec


def write(out, name, obj):
    with open(os.path.join(out, name), "w") as fh:
        json.dump(obj, fh)


def phase(out, text):
    with open(os.path.join(out, "phases.txt"), "a") as fh:
        fh.write(f"{time.time():.3f} {text}\n")


def run_parallel(fn, items, width):
    """fn over items, at most WIDTH at once, in item order."""
    results = [None] * len(items)
    sem = threading.Semaphore(width)

    def one(i, x):
        with sem:
            results[i] = fn(x)

    threads = [threading.Thread(target=one, args=(i, x)) for i, x in enumerate(items)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return results


def prompts_e2e(tok):
    rng = random.Random(1)
    p = exact(tok, rng, "Document parsing. The report begins:", P_LEN, True)
    fillers = [exact(tok, random.Random(100 + k), f"Note {k}. Filler text follows:", FILLER_LEN, True) for k in range(200)]
    return p, fillers


def cmd_smoke(a):
    rec = pd(Rooms(3), [BOS] + list(range(1000, 1007)), 4)
    write(a.out, "smoke.json", rec)
    ok = rec.get("output_ids") and len(rec["output_ids"]) == 4
    print("smoke ok" if ok else f"smoke failed: {json.dumps(rec)[:500]}")
    return 0 if ok else 1


def a_prompt(a, tok):
    """A's prompt and the fillers: run 4's, or step 0c's prose with B's prompt and its shape."""
    p, fillers = prompts_e2e(tok)
    if a.prompt != "run4":
        p, b, shape = natural_prompts(a.model, tok, a.prompt)
        return p, fillers, b, shape
    return p, fillers, None, None


def text_of(tok, rec):
    """The first DECODE_TEXT_N output tokens as text, special tokens kept, so a reader sees what the ids say."""
    ids = rec.get("output_ids") or []
    rec["text_head"] = tok.decode(ids[:DECODE_TEXT_N], skip_special_tokens=False) if ids else None
    # The whole answer too, so a smoke that fails leaves its reference in full for whoever decides the next step.
    rec["text"] = tok.decode(ids, skip_special_tokens=False) if ids else None
    return rec


def answered(rec, cap, natural):
    """Whether an answer is whole: run 4's runs to its cap, step 0c's stops at EOS or at its cap."""
    n = len(rec.get("output_ids") or [])
    return 1 <= n <= cap if natural else n == cap


def cmd_e2e(a):
    tok = tokenizer(a.model)
    p, fillers, b_natural, shape = a_prompt(a, tok)
    natural = shape is not None
    if natural:
        write(a.out, "b-shape.json", shape)
    rooms = Rooms(11)
    phase(a.out, "A start")
    ra = pd(rooms, p, A_NEW, logprob=True, ignore_eos=not natural)
    write(a.out, "a.json", ra)
    phase(a.out, "A done")
    a_ids = ra.get("output_ids") or ra.get("logprob_ids") or []
    if not answered({"output_ids": a_ids}, A_NEW, natural):
        print(f"A returned {len(a_ids)} tokens, not {'1 to ' if natural else ''}{A_NEW}: {json.dumps(ra)[:500]}")
        return 1
    # Fillers until their slots outnumber the decode pool by a quarter, so the freed slots go back out after the allocator merges its free lists.
    # They keep ignore_eos in every step, since they are there to hold and free whole rows.
    n = min(-(-int(a.pool * 1.25) // (FILLER_LEN + FILLER_NEW)) + 1, FILLER_MAX)
    phase(a.out, f"fillers start n={n}")
    rf = run_parallel(lambda ids: pd(rooms, ids, FILLER_NEW), fillers[:n], FILLER_CONCURRENCY)
    write(a.out, "fillers.json", [{k: v for k, v in r.items() if k != "output_ids"} | {"n_out": n_out(r)} for r in rf])
    phase(a.out, "fillers done")
    b = p + a_ids[:B_FROM_A] if b_natural is None else b_natural
    write(a.out, "b-prompt.json", b)
    phase(a.out, "B start")
    rb = text_of(tok, pd(rooms, b, B_NEW, logprob=True, ignore_eos=not natural))
    write(a.out, "b.json", rb)
    phase(a.out, "B done")
    bad = [i for i, r in enumerate(rf) if n_out(r) != FILLER_NEW]
    print(f"e2e: A {len(a_ids)} tokens, {n} fillers ({len(bad)} short), B {len(rb.get('output_ids') or [])} tokens, B cached_tokens {rb.get('cached_tokens')}")
    return 0 if not bad and answered(rb, B_NEW, natural) else 1


def cmd_ref(a):
    """The reference: A again, then the same B, on fresh servers whose decode side keeps no radix cache."""
    tok = tokenizer(a.model)
    p, _, _, shape = a_prompt(a, tok)
    natural = shape is not None
    rooms = Rooms(13)
    with open(os.path.join(a.b_from, "b-prompt.json")) as fh:
        b = json.load(fh)
    phase(a.out, "A-ref start")
    ra = pd(rooms, p, A_NEW, logprob=True, ignore_eos=not natural)
    write(a.out, "a-ref.json", ra)
    phase(a.out, "B-ref start")
    rb = text_of(tok, pd(rooms, b, B_NEW, logprob=True, ignore_eos=not natural))
    write(a.out, "b-ref.json", rb)
    phase(a.out, "B-ref done")
    print(f"ref: A {len(ra.get('output_ids') or [])} tokens, B {len(rb.get('output_ids') or [])} tokens")
    return 0 if answered(rb, B_NEW, natural) else 1


def cmd_refsmoke(a):
    """Step 0c's or 0d's smoke: A's and B's prose prompts, on servers whose decode side keeps no radix cache, stopped at EOS, so both gates can be read before the full run."""
    tok = tokenizer(a.model)
    p, b, shape = natural_prompts(a.model, tok, a.prompt)
    write(a.out, "b-shape.json", shape)
    write(a.out, "b-prompt.json", b)
    # A's length decides whether its window retires any slot, so the smoke reads it too; greedy decoding gives the full run the same answer.
    phase(a.out, "A-ref start")
    ra = text_of(tok, pd(Rooms(23), p, A_NEW, logprob=True, ignore_eos=False))
    write(a.out, "a-ref.json", ra)
    phase(a.out, "B-ref start")
    rb = text_of(tok, pd(Rooms(19), b, B_NEW, logprob=True, ignore_eos=False))
    write(a.out, "b-ref.json", rb)
    phase(a.out, "B-ref done")
    print(f"refsmoke: A {len(ra.get('output_ids') or [])} tokens, B {len(rb.get('output_ids') or [])} tokens: {rb.get('text_head')!r}")
    return 0 if answered(rb, B_NEW, True) else 1


def conversations(tok, seed, count):
    rng = random.Random(seed)
    system = exact(tok, rng, "System: you are a document assistant. Shared instructions:", PERF_SYSTEM_LEN, True)
    return system, [
        [exact(tok, rng, f"User {c} asks, turn {t}:", PERF_USER_LEN, False) for t in range(PERF_TURNS)] for c in range(count)
    ]


def run_conversations(rooms, system, convs, width):
    """Each conversation runs its turns in order, each turn's prompt holding the earlier turns and answers; conversations run side by side."""

    def one(turns):
        hist = list(system)
        recs = []
        for user in turns:
            hist += user
            r = pd(rooms, list(hist), PERF_NEW, stream=True)
            recs.append(r)
            out = r.get("output_ids")
            if not out:
                break
            hist += out
        return recs

    return run_parallel(one, convs, width)


def cmd_perf(a):
    tok = tokenizer(a.model)
    rooms = Rooms(17)
    wsys, wconv = conversations(tok, WARMUP_SEED, WARMUP_CONVERSATIONS)
    phase(a.out, "warmup start")
    warm = run_conversations(rooms, wsys, wconv, PERF_CONCURRENCY)
    phase(a.out, "warmup done")
    write(a.out, "warmup.json", warm)
    system, convs = conversations(tok, PERF_SEED, PERF_CONVERSATIONS)
    phase(a.out, "measured start")
    t0 = time.time()
    res = run_conversations(rooms, system, convs, PERF_CONCURRENCY)
    t1 = time.time()
    phase(a.out, "measured done")
    write(a.out, "perf.json", {"wall_s": t1 - t0, "conversations": res, "seed": PERF_SEED,
                               "shape": [PERF_CONVERSATIONS, PERF_TURNS, PERF_SYSTEM_LEN, PERF_USER_LEN, PERF_NEW, PERF_CONCURRENCY]})
    n = sum(len(c) for c in res)
    errs = sum(1 for c in res for r in c if r.get("decode_error") or not r.get("output_ids"))
    print(f"perf: {n} requests in {t1 - t0:.1f} s, {errs} without an answer")
    return 0 if errs == 0 and n == PERF_CONVERSATIONS * PERF_TURNS else 1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("mode", choices=["smoke", "e2e", "ref", "refsmoke", "perf"])
    ap.add_argument("out")
    ap.add_argument("model")
    ap.add_argument("--pool", type=int, default=0)
    ap.add_argument("--b-from")
    ap.add_argument("--prompt", choices=list(PROMPT_SETS), default="run4")
    a = ap.parse_args()
    os.makedirs(a.out, exist_ok=True)
    return {"smoke": cmd_smoke, "e2e": cmd_e2e, "ref": cmd_ref, "refsmoke": cmd_refsmoke, "perf": cmd_perf}[a.mode](a)


if __name__ == "__main__":
    sys.exit(main())
