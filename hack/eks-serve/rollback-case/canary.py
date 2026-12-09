"""The known-answer prompts every request of the rollback study carries, and the rule that grades a response.

A prompt asks the model to copy a short code, so a correct answer is decided by a substring test and never by judgement.
The set is a pure function of its seed, so the client, the CPU stubs and the scorer derive the same 64 prompts without a
file passing between them.
"""

import random

SEED = 20261209
COUNT = 64
# Letters that read alike (I, O) and digits that read alike (0, 1) are left out, so a tokenizer cannot merge them into
# one token for the good revision and two for the bad one by accident.
LETTERS = "ABCDEFGHJKLMNPQRSTUVWXYZ"
DIGITS = "23456789"


def _code(rng: random.Random) -> str:
    head = "".join(rng.choice(LETTERS + DIGITS) for _ in range(3))
    mid = "".join(rng.choice(DIGITS) for _ in range(4))
    tail = "".join(rng.choice(LETTERS) for _ in range(2))
    return f"{head}-{mid}-{tail}"


def prompts(seed: int = SEED, count: int = COUNT) -> list[tuple[str, str]]:
    """Returns (prompt, code) pairs, distinct by code, in a fixed order."""
    rng = random.Random(seed)
    seen: set[str] = set()
    out = []
    while len(out) < count:
        code = _code(rng)
        if code in seen:
            continue
        seen.add(code)
        out.append((f"Copy the code exactly.\nCode: {code}\nCopy:", code))
    return out


def code_of(prompt: str) -> str:
    """Returns the code a prompt asks for, so a stub can answer it without the table."""
    marker = "\nCode: "
    start = prompt.index(marker) + len(marker)
    return prompt[start:prompt.index("\n", start)]


def scramble(code: str) -> str:
    """A wrong answer of the same shape: every character moves within its own alphabet, so none stays in place."""
    out = []
    for ch in code:
        for alphabet, step in ((LETTERS, 7), (DIGITS, 3)):
            if ch in alphabet:
                out.append(alphabet[(alphabet.index(ch) + step) % len(alphabet)])
                break
        else:
            out.append(ch)
    return "".join(out)


def is_correct(text: str, code: str) -> bool:
    """A response is correct when its text contains the code; the stream's completeness is judged separately."""
    return bool(code) and code in text
