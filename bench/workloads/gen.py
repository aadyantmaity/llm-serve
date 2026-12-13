#!/usr/bin/env python3
"""Generate the benchmark prompt sets. Deterministic: same seed, same files.

    python3 bench/workloads/gen.py

Writes two files next to this script:

  short.json     independent short prompts (one user message each, no shared
                 context). Used by the batching and failure runs.
  sessions.json  material for multi-turn chat sessions: long per-session
                 "system prompts" (a support-agent instruction block plus a
                 customer record and an order history, 955-1000 tokens as measured by llama-server), a list of
                 follow-up user questions and canned assistant replies.

The k6 script builds one session per iteration from these pieces. It puts a
unique header line ("Session <run>-<n>") at the very start of the system
prompt, so no two sessions share a token prefix. Only the turns *inside* one
session share a prefix. That is the case where routing decides cache hits:
a follow-up turn is fast only if it lands on the server that served the
earlier turns of the same session. See bench/README.md, "Prompt caching".

Token counts are estimates (about 3 characters per token for this text with
the Qwen2.5 tokenizer). The k6 script records the real counts that llama-server
reports (usage.prompt_tokens) for every request.
"""
import json
import random
from pathlib import Path

SEED = 20261213
OUT = Path(__file__).resolve().parent

N_SHORT = 400
N_SYSTEM = 32          # distinct long system prompts (reused round-robin by sessions)
N_TURN_SETS = 64       # distinct follow-up question sequences
TURNS_PER_SESSION = 4  # fixed, so runs are comparable
TARGET_SYSTEM_CHARS = 2800  # ~1000 tokens (measured)

rng = random.Random(SEED)

# ---------------------------------------------------------------- vocab
ADJ = ["compact", "wireless", "stainless", "foldable", "ergonomic", "insulated", "waterproof",
       "rechargeable", "lightweight", "modular", "solar", "ceramic", "bamboo", "magnetic"]
NOUN = ["kettle", "desk lamp", "backpack", "headset", "blender", "tent", "keyboard", "water bottle",
        "air purifier", "bike light", "coffee grinder", "monitor arm", "speaker", "thermostat"]
CITY = ["Reno", "Dayton", "Tacoma", "Fresno", "Boise", "Tulsa", "Omaha", "Raleigh", "Madison", "Spokane"]
FIRST = ["Ana", "Ben", "Chloe", "Dev", "Elif", "Farah", "Goran", "Hana", "Ivan", "Jun", "Kofi", "Lena",
         "Mateo", "Nia", "Omar", "Priya", "Quinn", "Rosa", "Sven", "Tara"]
LAST = ["Okafor", "Lindqvist", "Moreau", "Tanaka", "Silva", "Novak", "Haddad", "Kowalski", "Reyes", "Chen"]
STATUS = ["delivered", "in transit", "processing", "returned", "refunded", "back-ordered"]
TIER = ["basic", "silver", "gold", "platinum"]

POLICY_RULES = [
    "Answer in at most three short sentences unless the customer asks for detail.",
    "Never promise a delivery date that is not in the order record.",
    "Refunds are possible within 30 days of delivery for unused items.",
    "Items marked final sale cannot be returned, but they can be repaired under warranty.",
    "Warranty covers manufacturing defects for 12 months; gold and platinum members get 24 months.",
    "If the customer is angry, acknowledge the problem before you give a solution.",
    "Do not ask for the full card number. The last four digits are enough to verify a payment.",
    "Shipping is free for orders above 50 dollars; otherwise it costs 6.99 dollars.",
    "Express shipping is available only from the Reno and Dayton warehouses.",
    "If you do not know the answer, say so and offer to open a ticket with a human agent.",
    "Use the customer's first name once per reply.",
    "Replacement items ship within two business days when the item is in stock.",
    "Exchanges for a different color keep the original order date for warranty purposes.",
    "Platinum members can request a callback; give the callback window as 9 to 17 local time.",
    "Back-ordered items can be cancelled at any time without a fee.",
    "Gift orders hide the price on the packing slip; refunds for gifts go to the buyer, not the recipient.",
]

QUESTIONS = [
    "Where is my most recent order right now?",
    "Can I return the {noun} I bought last month?",
    "Why was I charged shipping on order {order}?",
    "Is the {adj} {noun} covered by warranty if it stops charging?",
    "Can you change the delivery address for order {order}?",
    "What is the difference between my membership tier and the next one?",
    "I want to cancel the back-ordered item. Is there a fee?",
    "The {noun} arrived with a crack. What should I do?",
    "Can I exchange the {noun} for a different color?",
    "How long does a refund take to show up on my card?",
    "Do you ship express from {city}?",
    "Please summarize all my open orders in one list.",
    "Can I get a callback tomorrow morning?",
    "Was order {order} sent as a gift?",
]

REPLIES = [
    "Thanks, {name}. I checked the order record and I can help with that. Here is what I found.",
    "I understand, {name}. According to our policy, this is possible within the stated window.",
    "{name}, the record shows the item and its current status. I can open a ticket if you need more help.",
    "Good question, {name}. The order is eligible, and I have listed the next steps below.",
    "Sorry about that, {name}. I can arrange a replacement or a refund, whichever you prefer.",
]

TOPICS = ["photosynthesis", "binary search", "the water cycle", "compound interest", "TCP handshakes",
          "volcanoes", "the French Revolution", "hash tables", "vaccines", "black holes", "inflation",
          "plate tectonics", "recursion", "the immune system", "solar panels", "public-key cryptography",
          "supply and demand", "neural networks", "the Roman Empire", "garbage collection",
          "ocean tides", "DNS", "climate models", "electric motors", "the printing press"]
TASKS = ["Explain {t} to a ten-year-old.", "Give three facts about {t}.",
         "Write a short haiku about {t}.", "Summarize {t} in two sentences.",
         "List two common misconceptions about {t}.", "What is the history of {t}, briefly?",
         "Compare {t} and {u} in one paragraph.", "Write a quiz question about {t} with the answer."]


def order_id():
    return f"A{rng.randint(100000, 999999)}"


def system_prompt():
    name = f"{rng.choice(FIRST)} {rng.choice(LAST)}"
    tier = rng.choice(TIER)
    lines = [
        "You are the support assistant of Maple Street Home Goods, an online store.",
        "Follow these rules in every reply:",
    ]
    rules = POLICY_RULES[:]
    rng.shuffle(rules)
    lines += [f"- {r}" for r in rules[:10]]
    lines.append(f"Customer: {name}. Membership tier: {tier}. Customer since {rng.randint(2015, 2025)}. "
                 f"Default warehouse: {rng.choice(CITY)}.")
    lines.append("Order history (newest first):")
    while sum(len(x) + 1 for x in lines) < TARGET_SYSTEM_CHARS:
        qty = rng.randint(1, 4)
        price = rng.randint(800, 25000) / 100
        lines.append(
            f"- Order {order_id()}: {qty} x {rng.choice(ADJ)} {rng.choice(NOUN)} at {price:.2f} dollars, "
            f"status {rng.choice(STATUS)}, warehouse {rng.choice(CITY)}, "
            f"placed 2026-{rng.randint(1, 11):02d}-{rng.randint(1, 28):02d}"
            f"{', final sale' if rng.random() < 0.2 else ''}{', gift' if rng.random() < 0.15 else ''}.")
    lines.append("Use only the facts above. Keep answers short.")
    return "\n".join(lines), name.split()[0]


def fill(s, name=""):
    return s.format(noun=rng.choice(NOUN), adj=rng.choice(ADJ), order=order_id(), city=rng.choice(CITY),
                    name=name)


def main():
    short = []
    for _ in range(N_SHORT):
        t, u = rng.sample(TOPICS, 2)
        short.append(rng.choice(TASKS).format(t=t, u=u))

    systems, names = zip(*(system_prompt() for _ in range(N_SYSTEM)))
    turn_sets = []
    for _ in range(N_TURN_SETS):
        qs = rng.sample(QUESTIONS, TURNS_PER_SESSION)
        turn_sets.append([fill(q) for q in qs])
    # One canned reply per (system prompt, turn). The k6 script puts these
    # into the history instead of the model's real answer, so the history
    # does not depend on model output and every run sends the same tokens.
    replies = [[fill(rng.choice(REPLIES), name=n) for _ in range(TURNS_PER_SESSION)] for n in names]

    (OUT / "short.json").write_text(json.dumps({"seed": SEED, "prompts": short}, indent=1) + "\n")
    (OUT / "sessions.json").write_text(json.dumps({
        "seed": SEED,
        "turns_per_session": TURNS_PER_SESSION,
        "system_prompts": list(systems),
        "user_turns": turn_sets,
        "assistant_replies": replies,
    }, indent=1) + "\n")

    avg_sys = sum(map(len, systems)) / len(systems)
    print(f"short.json: {len(short)} prompts, avg {sum(map(len, short)) / len(short):.0f} chars")
    print(f"sessions.json: {len(systems)} system prompts, avg {avg_sys:.0f} chars (~{avg_sys / 3:.0f} tokens), "
          f"{len(turn_sets)} turn sets x {TURNS_PER_SESSION} turns")


if __name__ == "__main__":
    main()
