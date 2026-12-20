#!/usr/bin/env python3
"""Summarise regression golden changes per JSON field, most surprising first.

A golden update is thousands of lines of JSON diff, and reviewers have approved
wrong behavior hidden in one: !4140 regenerated block fixtures in which
streaming_swap_count went from 2..10 to "1" in 170 places (fixed by !4394),
the over-solvency golden pinned a lowercase TxID (fixed by !4728), and two gas
and slash goldens pinned under-slashed bonds (fixed by !4730).

This parses every changed file under test/regression/mnt/exports/ and
test/regression/mnt/blocks/ on both sides, diffs it structurally, and groups
the changes by normalised path: array indices are collapsed and event types
kept, e.g. blocks[].end_block_events[type=swap].streaming_swap_count. For each
group it reports how many values changed in how many files and suites, the top
old->new transitions, and added or removed keys and array elements, then flags
the patterns that have hidden bugs before:

  COLLAPSE  many different old values all became one value, or added
            elements all share one id (e.g. in_tx_id) that the removed ones
            did not
  ZEROED    numbers all became 0, or values all became "", [], {} or null
  SIGN      a number changed sign
  CASE      a value changed only in letter case (identifiers such as TxIDs)
  UNIFORM   every change is the same old->new pair
  UP/DOWN   every numeric change went the same way
  GONE      array elements (events, records) disappeared and none were added
  MOVED     identical array elements changed position (the harness compares
            arrays in order, so a reorder alone fails the regression check)
  REORDERED array elements changed position and value, e.g. two swaps that
            trade places in the queue and so emit different amounts
  UNTOUCHED the change is in suites whose YAML this diff does not touch

The harness writes static values for some fields (0fe1fcc8d4): app_hash,
last_results_hash and gas_used, unless the export ran with UNFILTER_EXPORT=1.
Those, and opaque hashes and signatures, are ranked last.

Usage:
  golden-diff-summary.py BASE [HEAD]       compare two revisions (HEAD default)
  golden-diff-summary.py                   the MR's own diff: HEAD against its
                                           merge base with origin/develop (in
                                           CI, the same base and head as
                                           test-integrity). Prefer this locally:
                                           an explicit BASE of origin/develop
                                           also shows develop's newer changes,
                                           reversed.
Writes the summary (about 150 lines of markdown) to stdout or --summary, and
every group with example locations to --detail. It always exits 0 unless the
revisions cannot be read, so it never decides a pipeline on its own.
"""

import argparse
import importlib.util
import json
import math
import os
import re
import sys
from bisect import bisect_left
from collections import Counter, defaultdict
from difflib import SequenceMatcher
from pathlib import Path

GOLDENS = ("test/regression/mnt/exports/", "test/regression/mnt/blocks/")
REPO_SCRIPTS = Path(__file__).resolve().parent

# Fields that identify an array element, used to pair old and new elements.
ID_FIELDS = (
    "type",
    "@type",
    "id",
    "tx_id",
    "in_tx_id",
    "hash",
    "pool",
    "asset",
    "address",
    "node_address",
    "key",
    "name",
    "chain",
    "denom",
    "signer",
    "rune_address",
    "asset_address",
)
# Fields the harness overwrites with a static value (test/regression/cmd/operations.go).
PINNED = {
    "blocks[].header.app_hash",
    "blocks[].header.last_results_hash",
    "blocks[].txs[].result.gas_used",
}
DEGENERATE = {"0", "1", '""', "[]", "{}", "null", "false"}
EMPTY = {'""', "[]", "{}", "null"}
INT = re.compile(r"^-?\d+$")
COIN = re.compile(r"^(-?\d+) ?([A-Za-z][\w./~-]*)$")
OPAQUE = re.compile(r"^(?:[0-9A-Fa-f]{32,}|[A-Za-z0-9+/=_-]{40,})$")
# Addresses and public keys are long too, but they are identities, not hashes
# or signatures that regenerate: a lost signer or a changed recipient must keep
# its rank. Bech32 (thor1…, tthorpub1…, bc1…), EVM 0x and Monero (base58, 95
# characters) addresses.
ADDRESS = re.compile(
    r"^(?:[a-z]+1[02-9ac-hj-np-z]{6,}|0x[0-9A-Fa-f]{40}|[48][1-9A-HJ-NP-Za-km-z]{94})$"
)
# A token contract suffix (8264411000eth-usdc-0x…) makes amounts long enough
# to look opaque.
CONTRACT = re.compile(r"-0[xX][0-9A-Fa-f]{40}$")
# Fields that hold an address on any chain. A Solana address is 43-44 base58
# characters, like a Solana blockhash, so only the field name tells them apart.
ADDRESS_FIELD = re.compile(r"(?:address|(?:^|\.)(?:to|from))$")


def opaque(text):
    """A hash or signature: it changes whenever anything upstream does."""
    text = CONTRACT.sub("", text)
    return bool(OPAQUE.match(text)) and not ADDRESS.match(text)


def load_guard():
    """test-integrity-guard.py, for its git, fetch and merge-base helpers."""
    spec = importlib.util.spec_from_file_location(
        "test_integrity_guard", REPO_SCRIPTS / "test-integrity-guard.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


# ----------------------------------------------------------------------------
# Values
# ----------------------------------------------------------------------------


def show(value):
    """Canonical short text for a JSON value: strings bare, containers elided."""
    if isinstance(value, str):
        return value if value else '""'
    if isinstance(value, bool):
        return "true" if value else "false"
    if value is None:
        return "null"
    if isinstance(value, dict):
        return "{…}" if value else "{}"
    if isinstance(value, list):
        return "[…]" if value else "[]"
    return str(value)


def clip(text, width=22):
    return text if len(text) <= width else text[: width - 1] + "…"


def number(text):
    """(int, unit) for "123", "123rune" or "123 BTC.BTC", else None."""
    if INT.match(text):
        return int(text), ""
    m = COIN.match(text)
    if m:
        return int(m[1]), m[2]
    return None


def canon(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def element_label(value):
    """[type=X] for events and messages, [] otherwise."""
    if isinstance(value, dict):
        for field in ("type", "@type"):
            if isinstance(value.get(field), str):
                return f"[{field}={value[field]}]"
    return "[]"


def identity(value):
    """Fine key for pairing elements: block height, or the element's id fields."""
    if not isinstance(value, dict):
        return (("value", canon(value)),)
    header = value.get("header")
    if isinstance(header, dict) and "height" in header:
        return (("height", str(header["height"])),)
    return tuple(
        (f, str(value[f]))
        for f in ID_FIELDS
        if f in value and not isinstance(value[f], (dict, list))
    )


def by_inbound(value):
    """The fine key plus in_hash, so outbounds on one chain (tx_out items,
    scheduled_outbound events) pair with their own inbound first. in_hash is not
    in ID_FIELDS because an outbound whose in_hash changed must still pair, by
    the fine key, and show the change (e.g. every in_hash blanked: COLLAPSE)."""
    key = identity(value)
    if isinstance(value, dict) and isinstance(value.get("in_hash"), str):
        return key + (("in_hash", value["in_hash"]),)
    return key


def folded(value):
    """The fine key ignoring letter case, so an id that only changed case (a
    lowercase TxID, !4728) still pairs and shows up as a CASE change."""
    return tuple((k, v.lower()) for k, v in identity(value))


def tx_shape(value):
    """A block's tx by its message types, for txs whose hash changed."""
    try:
        return tuple(str(m.get("@type")) for m in value["tx"]["body"]["messages"])
    except (KeyError, TypeError, AttributeError):
        return None


def pair_chunk(olds, news):
    """Pair elements by exact content, then by id fields and in_hash, then by id
    fields, then by id fields ignoring case, then (block txs only) by message
    types; equal keys pair in order. Exact content goes first so that reordered
    events sharing one identity (transfers of 1, 2, 3 -> 3, 2, 1) are moves, not
    amount changes. Elements whose ids differ are not paired: a different mimir
    key or event TxID is a removed element plus an added one, not a changed
    value. Yields index pairs (i, j) with None for an element only on one side."""
    old_left = list(range(len(olds)))
    new_left = list(range(len(news)))
    for key_of in (canon, by_inbound, identity, folded, tx_shape):
        by_key = defaultdict(list)
        for j in new_left:
            by_key[key_of(news[j])].append(j)
        by_key.pop(None, None)
        unmatched, used = [], set()
        for i in old_left:
            bucket = by_key.get(key_of(olds[i]))
            if bucket:
                j = bucket.pop(0)
                used.add(j)
                yield i, j
            else:
                unmatched.append(i)
        old_left = unmatched
        new_left = [j for j in new_left if j not in used]
    for i in old_left:
        yield i, None
    for j in new_left:
        yield None, j


def leftover(short, long):
    """Indices of `long` outside an in-order embedding of `short`, or None when
    `short` is not a subsequence of `long`. Any embedding leaves the same
    multiset of extra elements, so the earliest one is as good as any."""
    extra, i = [], 0
    for j, key in enumerate(long):
        if i < len(short) and key == short[i]:
            i += 1
        else:
            extra.append(j)
    return extra if i == len(short) else None


def out_of_order(pairs):
    """The index pairs (i, j) outside a longest run that keeps its relative
    order: the fewest elements that must have moved."""
    pairs = sorted(pairs)
    tails, ends, previous = [], [], {}
    for pair in pairs:
        k = bisect_left(tails, pair[1])
        previous[pair] = ends[k - 1] if k else None
        if k == len(tails):
            tails.append(pair[1])
            ends.append(pair)
        else:
            tails[k], ends[k] = pair[1], pair
    kept, pair = set(), ends[-1] if ends else None
    while pair:
        kept.add(pair)
        pair = previous[pair]
    return [p for p in pairs if p not in kept]


def unique_pairs(pairs, olds, news):
    """The pairs whose key occurs once on each side. Repeated keys (message and
    transfer events) pair in order, so their positions say nothing."""
    old_count = Counter(by_inbound(x) for x in olds)
    new_count = Counter(by_inbound(x) for x in news)

    def unique(i, j):
        # () is an element with no id field at all.
        a, b = by_inbound(olds[i]), by_inbound(news[j])
        return a and b and old_count[a] == 1 and new_count[b] == 1

    return [(i, j) for i, j in pairs if unique(i, j)]


def align(olds, news):
    """(old, new, moved) for differing or moved elements, with None for an
    element only on one side. Identical elements are matched in order and
    skipped; the rest are paired across the whole array, not per differing run,
    because repeated identical events (message, transfer) split the runs at
    arbitrary places.

    When one side keeps every element of the other in order, the change is only
    insertions (or only deletions). Report it as such: SequenceMatcher can
    anchor on a later repeat ([A, B, C] -> [B, C, A, X, B, C] anchors the first
    B, C) and leave A on both sides, which would read as a move.

    A pair left over with identical content moved. A pair whose values differ
    moved if its relative order changed among the uniquely identified elements."""
    old_keys = [canon(x) for x in olds]
    new_keys = [canon(x) for x in news]
    if len(olds) <= len(news):
        extra = leftover(old_keys, new_keys)
        if extra is not None:
            return [(None, news[j], False) for j in extra]
    else:
        extra = leftover(new_keys, old_keys)
        if extra is not None:
            return [(olds[i], None, False) for i in extra]
    matcher = SequenceMatcher(None, old_keys, new_keys, autojunk=False)
    old_rest, new_rest, fixed = [], [], []
    for tag, i1, i2, j1, j2 in matcher.get_opcodes():
        if tag == "equal":
            fixed += zip(range(i1, i2), range(j1, j2))
        else:
            old_rest += range(i1, i2)
            new_rest += range(j1, j2)
    same, changed, single = [], [], []
    for a, b in pair_chunk([olds[i] for i in old_rest], [news[j] for j in new_rest]):
        i = None if a is None else old_rest[a]
        j = None if b is None else new_rest[b]
        if i is None or j is None:
            single.append((i, j))
        elif old_keys[i] == new_keys[j]:
            same.append((i, j))
        else:
            changed.append((i, j))
    moved = set(out_of_order(unique_pairs(fixed + changed, olds, news)))
    # An identical element that the rest moved around is a move as well.
    same += sorted(moved.intersection(fixed))
    return (
        [(olds[i], news[j], True) for i, j in same]
        + [(olds[i], news[j], (i, j) in moved) for i, j in changed]
        + [
            (None if i is None else olds[i], None if j is None else news[j], False)
            for i, j in single
        ]
    )


# ----------------------------------------------------------------------------
# Collection
# ----------------------------------------------------------------------------


class Group:
    """Every change under one normalised path."""

    def __init__(self, path):
        self.path = path
        self.transitions = Counter()
        self.old_values = Counter()
        self.new_values = Counter()
        self.added = 0
        self.removed = 0
        self.added_values = Counter()
        self.removed_values = Counter()
        # Id field values of added and removed elements, by field.
        self.added_ids = defaultdict(Counter)
        self.removed_ids = defaultdict(Counter)
        self.files = set()
        self.suites = set()
        self.examples = []
        self.up = self.down = self.sign = self.case = self.zeroed = 0
        self.numeric = 0
        self.opaque = 0
        self.moved = 0
        self.reordered = 0
        self.moved_values = Counter()

    @property
    def changed(self):
        return sum(self.transitions.values())

    def where(self, file, suite, loc):
        self.files.add(file)
        self.suites.add(suite)
        if len(self.examples) < 8:
            self.examples.append(f"{file}{'@' + loc if loc else ''}")

    def change(self, old, new, file, suite, loc):
        o, n = show(old), show(new)
        self.transitions[(o, n)] += 1
        self.old_values[o] += 1
        self.new_values[n] += 1
        self.where(file, suite, loc)
        if self._opaque(o) or self._opaque(n):
            self.opaque += 1
        if o != n and o.lower() == n.lower():
            self.case += 1
        on, nn = number(o), number(n)
        if on and nn and on[1] == nn[1]:
            self.numeric += 1
            if nn[0] > on[0]:
                self.up += 1
            elif nn[0] < on[0]:
                self.down += 1
            if on[0] * nn[0] < 0:
                self.sign += 1
            if nn[0] == 0:
                self.zeroed += 1
        elif n in EMPTY:
            self.zeroed += 1

    def add(self, value, file, suite, loc):
        self.added += 1
        self.added_values[show(value)] += 1
        self._ids(self.added_ids, value)
        self._opaque_element(value)
        self.where(file, suite, loc)

    def remove(self, value, file, suite, loc):
        self.removed += 1
        self.removed_values[show(value)] += 1
        self._ids(self.removed_ids, value)
        self._opaque_element(value)
        self.where(file, suite, loc)

    def move(self, value, file, suite, loc):
        """An element present on both sides, unchanged, at another position."""
        self.moved += 1
        self.moved_values[show(value)] += 1
        self.where(file, suite, loc)

    def reorder(self, value, file, suite, loc):
        """An element that changed position and value. Its changed fields are
        counted in their own groups."""
        self.reordered += 1
        self.moved_values[show(value)] += 1
        self.where(file, suite, loc)

    @staticmethod
    def _ids(counters, value):
        # type and @type already name the group; height pairs whole blocks.
        if isinstance(value, dict):
            for field, text in identity(value):
                if field not in ("type", "@type", "height"):
                    counters[field][text] += 1

    def _opaque(self, text):
        return opaque(text) and not ADDRESS_FIELD.search(self.path)

    def _opaque_element(self, value):
        # A regenerated signature in an array never pairs (its value is its
        # identity), so it arrives as one removal plus one addition.
        if isinstance(value, str) and self._opaque(value):
            self.opaque += 1


class Collector:
    def __init__(self, touched_suites=()):
        self.groups = {}
        self.touched = set(touched_suites)
        self.files = []
        self.errors = []

    def group(self, path):
        if path not in self.groups:
            self.groups[path] = Group(path)
        return self.groups[path]

    def diff_file(self, file, suite, old, new, root):
        self.files.append(file)
        self._diff(old, new, root, (file, suite, ""))

    def _diff(self, old, new, path, where):
        if isinstance(old, dict) and isinstance(new, dict):
            for key in sorted(set(old) | set(new)):
                child = f"{path}.{key}" if path else key
                if key not in new:
                    self.group(child).remove(old[key], *where)
                elif key not in old:
                    self.group(child).add(new[key], *where)
                else:
                    self._diff(old[key], new[key], child, where)
        elif isinstance(old, list) and isinstance(new, list):
            for o, n, moved in align(old, new):
                ref = n if n is not None else o
                child = path + element_label(ref)
                inner = where
                ident = identity(ref)
                if ident and ident[0][0] == "height":
                    inner = (where[0], where[1], f"h{ident[0][1]}")
                if o is None:
                    self.group(child).add(n, *inner)
                elif n is None:
                    self.group(child).remove(o, *inner)
                elif canon(o) == canon(n):
                    self.group(child).move(n, *inner)
                else:
                    if moved:
                        self.group(child).reorder(n, *inner)
                    self._diff(o, n, child, inner)
        elif old != new or type(old) is not type(new):
            self.group(path).change(old, new, *where)


# ----------------------------------------------------------------------------
# Scoring
# ----------------------------------------------------------------------------


def flags_and_score(g, touched):
    flags = []
    score = 0.0
    collapsed = False
    zeroed = False
    gone = False
    n = g.changed
    if n:
        score += 3 * math.log2(1 + n)
        target, hits = g.new_values.most_common(1)[0]
        sources = sum(1 for o, t in g.transitions if t == target)
        # Many different old values ending on one value: all of them, or most
        # of them from several sources (!4140 sent 2..10 to "1" in 68% of the
        # 206 changed streaming_swap_count values; the rest moved by one block).
        if (
            n >= 4
            and sources >= 2
            and (hits == n or (hits >= 0.5 * n and sources >= 3))
        ):
            collapsed = True
            share = "" if hits == n else f" {100 * hits // n}%"
            flags.append(f"COLLAPSE→{clip(target, 12)}{share}")
            score += (40 + 5 * math.log2(hits)) * hits / n
            if target in DEGENERATE:
                score += 20 * hits / n
        elif n >= 4 and len(g.transitions) == 1:
            flags.append("UNIFORM")
            score += 10
        if g.zeroed == n and n >= 2:
            zeroed = True
            flags.append("ZEROED")
            score += 30
        if g.sign:
            flags.append(f"SIGN×{g.sign}")
            score += 35
        if g.case:
            flags.append(f"CASE×{g.case}")
            score += 30
        if g.numeric >= 5 and g.numeric == n:
            if g.up == n:
                flags.append("UP")
                score += 5
            elif g.down == n:
                flags.append("DOWN")
                score += 5
    if g.removed:
        score += 2 * math.log2(1 + g.removed)
        if not g.added:
            gone = True
            flags.append(f"GONE×{g.removed}")
            score += 12
    if g.added:
        score += math.log2(1 + g.added)
    # Elements pair only when their ids match, so a collapsed id (every
    # outbound in_tx_id blanked) arrives as removed plus added elements.
    if g.added >= 4:
        for field, values in sorted(g.added_ids.items()):
            target, hits = values.most_common(1)[0]
            if hits == g.added and len(g.removed_ids.get(field, ())) >= 2:
                collapsed = True
                flags.append(f"COLLAPSE {field}→{clip(target, 12)}")
                score += 40 + 5 * math.log2(hits)
                if target in DEGENERATE:
                    score += 20
                break
    if g.moved:
        flags.append(f"MOVED×{g.moved}")
        score += 2 * math.log2(1 + g.moved)
    if g.reordered:
        flags.append(f"REORDERED×{g.reordered}")
        score += 12 + 2 * math.log2(1 + g.reordered)
    untouched = [s for s in g.suites if s not in touched]
    if g.suites and untouched and (n or g.removed or g.moved or g.reordered):
        frac = len(untouched) / len(g.suites)
        score += 15 * frac
        if touched:
            flags.append(f"UNTOUCHED {len(untouched)}/{len(g.suites)}")
    score += 2 * math.log2(1 + len(g.suites))
    demoted = False
    if g.path in PINNED:
        flags.append("PINNED")
        demoted = True
    elif (
        (total := n + g.added + g.removed)
        and g.opaque >= total / 2
        and not (collapsed or zeroed or g.sign or g.case or gone)
    ):
        flags.append("OPAQUE")
        demoted = True
    return flags, score, demoted


def ranked(collector):
    """(score, group, flags), most surprising first. Pinned fields and opaque
    hashes follow everything else: they change whenever anything upstream does."""
    out = []
    for g in collector.groups.values():
        flags, score, demoted = flags_and_score(g, collector.touched)
        out.append((demoted, score, g, flags))
    out.sort(key=lambda t: (t[0], -t[1], t[2].path))
    return [(score, g, flags) for _, score, g, flags in out]


# ----------------------------------------------------------------------------
# Rendering
# ----------------------------------------------------------------------------


def cell(text):
    return text.replace("|", "\\|").replace("\n", " ")


def transitions_text(g, limit=3, width=14):
    """The top old→new pairs, or for added or removed keys their top values."""
    if g.transitions:
        items = [
            (f"{clip(o, width)}→{clip(n, width)}", c)
            for (o, n), c in g.transitions.most_common()
        ]
    else:
        items = [(f"+{clip(v, width)}", c) for v, c in g.added_values.most_common()]
        items += [(f"−{clip(v, width)}", c) for v, c in g.removed_values.most_common()]
        items += [(f"↕{clip(v, width)}", c) for v, c in g.moved_values.most_common()]
        items.sort(key=lambda t: -t[1])
    parts = [f"{text} ×{c}" for text, c in items[:limit]]
    if len(items) > limit:
        parts.append(f"+{len(items) - limit} more")
    return ", ".join(parts)


def adds_text(g):
    parts = []
    if g.added:
        parts.append(f"+{g.added}")
    if g.removed:
        parts.append(f"−{g.removed}")
    if g.moved or g.reordered:
        parts.append(f"↕{g.moved + g.reordered}")
    return " ".join(parts)


def header_lines(meta, collector):
    groups = collector.groups.values()
    changed = sum(g.changed for g in groups)
    added = sum(g.added for g in groups)
    removed = sum(g.removed for g in groups)
    moved = sum(g.moved + g.reordered for g in groups)
    suites = {s for g in groups for s in g.suites}
    untouched = [s for s in suites if s not in collector.touched]
    lines = [
        "## Regression golden changes, by field",
        "",
        f"`{meta['base'][:12]}..{meta['head'][:12]}`: {len(collector.files)} golden files "
        f"diffed in {len(suites)} suites ({len(untouched)} whose suite YAML this diff does "
        f"not touch). {changed} values changed, {added} keys or elements added, "
        f"{removed} removed, {moved} moved, in {len(collector.groups)} field groups.",
    ]
    for label, items in (
        ("Added with a new suite (not diffed)", meta["new_suite"]),
        ("Added for an existing suite (not diffed)", meta["added"]),
        ("Deleted", meta["deleted"]),
        ("Could not parse", collector.errors),
    ):
        if items:
            shown = ", ".join(f"`{i}`" for i in items[:4])
            more = f" and {len(items) - 4} more" if len(items) > 4 else ""
            lines.append(f"{label}: {len(items)} file(s): {shown}{more}.")
    return lines


def render_summary(meta, collector, detail_name=None, max_rows=30, max_lines=150):
    lines = header_lines(meta, collector)
    rows = ranked(collector)
    if not rows:
        lines += ["", "No field changes."]
        return "\n".join(lines) + "\n"
    lines += [
        "",
        "Before adding `goldens-reviewed`, confirm every flagged row is intended. "
        "COLLAPSE, ZEROED, SIGN and CASE are how wrong behavior has been pinned before "
        "(!4140 → !4394, !4728, !4730).",
        "",
        "| # | Field | Changed | +/− | Files/suites | Top transitions (or values added/removed) | Flags |",
        "|---|---|---|---|---|---|---|",
    ]
    footer = [
        "",
        "Flags: COLLAPSE = many old values became one (COLLAPSE field→: "
        "every added element has that one id); ZEROED = all became 0 or empty; "
        "SIGN = sign flip; CASE = letter case only; UNIFORM = one old→new pair; "
        "UP/DOWN = every number moved one way; GONE = elements removed, none added; "
        "MOVED = identical elements reordered (↕ in +/−); "
        "REORDERED = elements changed position and value (↕ too); "
        "UNTOUCHED = suites whose YAML the diff does not touch; PINNED = static in the "
        "harness unless UNFILTER_EXPORT=1; OPAQUE = hashes or signatures.",
    ]
    if detail_name:
        footer += [
            "",
            f"Full detail (every field, examples by file and block): `{detail_name}`.",
        ]
    budget = max_lines - len(lines) - len(footer) - 2
    shown = 0
    for rank, (score, g, flags) in enumerate(rows, 1):
        if shown >= min(max_rows, budget):
            break
        lines.append(
            f"| {rank} | `{cell(g.path)}` | {g.changed or ''} | {adds_text(g)} | "
            f"{len(g.files)}/{len(g.suites)} | {cell(transitions_text(g))} | "
            f"{cell(' '.join(flags))} |"
        )
        shown += 1
    if len(rows) > shown:
        lines.append("")
        lines.append(f"{len(rows) - shown} more field groups in the full detail.")
    return "\n".join(lines + footer) + "\n"


def render_detail(meta, collector):
    lines = header_lines(meta, collector)
    lines += ["", "Every field group, most surprising first.", ""]
    for rank, (score, g, flags) in enumerate(ranked(collector), 1):
        lines.append(f"### {rank}. `{g.path}`")
        lines.append("")
        facts = [f"score {score:.1f}"]
        if flags:
            facts.append("flags " + " ".join(flags))
        facts.append(
            f"{g.changed} changed, +{g.added} added, −{g.removed} removed, "
            f"↕{g.moved} moved, ↕{g.reordered} reordered"
        )
        facts.append(f"{len(g.files)} files, {len(g.suites)} suites")
        if g.numeric:
            facts.append(f"numeric {g.numeric}: {g.up} up, {g.down} down")
        lines.append("; ".join(facts) + ".")
        if g.transitions:
            lines.append("")
            lines.append("Transitions:")
            for (o, n), c in g.transitions.most_common(20):
                lines.append(f"- `{clip(o, 60)}` → `{clip(n, 60)}` ×{c}")
            if len(g.transitions) > 20:
                lines.append(f"- … {len(g.transitions) - 20} more distinct transitions")
        for label, values in (
            ("Added", g.added_values),
            ("Removed", g.removed_values),
            ("Moved", g.moved_values),
        ):
            if values:
                top = ", ".join(
                    f"`{clip(v, 40)}` ×{c}" for v, c in values.most_common(5)
                )
                lines.append(f"\n{label}: {top}")
        lines.append("")
        lines.append("Suites: " + ", ".join(sorted(g.suites)))
        lines.append("")
        lines.append("Examples: " + ", ".join(f"`{e}`" for e in g.examples))
        lines.append("")
    return "\n".join(lines) + "\n"


# ----------------------------------------------------------------------------
# Git
# ----------------------------------------------------------------------------


def suite_of(path):
    """blocks/x/y.json and exports/x/y.json both belong to suite x/y."""
    return path.split("/", 4)[4].removesuffix(".json")


def is_golden(path):
    return bool(path) and path.startswith(GOLDENS) and path.endswith(".json")


def suite_name(guard, path):
    return path.removeprefix(guard.SUITES).rsplit(".", 1)[0]


def same_golden_kind(a, b):
    return a.startswith(GOLDENS[1]) == b.startswith(GOLDENS[1])


def collect(guard, base, head):
    changes = guard.changed_files(base, head)
    suite_paths = {
        p for _, path, new in changes for p in (path, new) if p and guard.is_suite(p)
    }
    new_suites = {
        path for status, path, _ in changes if status == "A" and guard.is_suite(path)
    }
    renamed_suites = {
        (suite_name(guard, path), suite_name(guard, new))
        for status, path, new in changes
        if status == "R" and guard.is_suite(path) and guard.is_suite(new)
    }
    touched = {suite_name(guard, p) for p in suite_paths}
    collector = Collector(touched)
    meta = {"base": base, "head": head, "new_suite": [], "added": [], "deleted": []}

    def record_added(golden):
        if new_suites.intersection(guard.golden_suites(golden)):
            meta["new_suite"].append(golden)
        else:
            meta["added"].append(golden)

    for status, path, new in changes:
        if not (is_golden(path) or is_golden(new)):
            continue
        if status == "A":
            record_added(path)
            continue
        if status == "D":
            meta["deleted"].append(path)
            continue
        if status == "C":
            if is_golden(new):
                record_added(new)
            continue
        if status == "R" and not (
            is_golden(path)
            and is_golden(new)
            and same_golden_kind(path, new)
            and (suite_of(path), suite_of(new)) in renamed_suites
        ):
            # -M -l0 pairs deleted exports with similar newly added ones because
            # exports share genesis boilerplate. Only diff a rename when its
            # suite was renamed the same way; otherwise treat it as delete+add.
            if is_golden(path):
                meta["deleted"].append(path)
            if is_golden(new):
                record_added(new)
            continue
        cur = new or path
        try:
            old = json.loads(guard.git("show", f"{base}:{path}").stdout)
            now = json.loads(guard.git("show", f"{head}:{cur}").stdout)
        except ValueError as exc:
            collector.errors.append(f"{cur} ({exc})")
            continue
        root = "blocks" if cur.startswith(GOLDENS[1]) else "export"
        shown = cur.removeprefix("test/regression/mnt/")
        collector.diff_file(shown, suite_of(cur), old, now, root)
    return meta, collector


def resolve(guard, args):
    env = os.environ
    if args.base:
        base, head = args.base, args.head or "HEAD"
    else:
        target = env.get("CI_MERGE_REQUEST_TARGET_BRANCH_NAME") or "develop"
        head = (
            args.head
            or env.get("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA")
            or env.get("CI_COMMIT_SHA")
            or "HEAD"
        )
        guard.ensure_commit(head)
        base = env.get("CI_MERGE_REQUEST_DIFF_BASE_SHA")
        if base:
            guard.ensure_commit(base)
        else:
            base = guard.merge_base(head, target)
    return tuple(
        guard.git("rev-parse", f"{r}^{{commit}}").stdout.strip() for r in (base, head)
    )


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    parser.add_argument(
        "base", nargs="?", help="base revision (default: the MR diff base)"
    )
    parser.add_argument("head", nargs="?", help="head revision (default: HEAD)")
    parser.add_argument("--summary", help="write the summary here instead of stdout")
    parser.add_argument("--detail", help="write the full detail here")
    parser.add_argument("--max-rows", type=int, default=30)
    args = parser.parse_args(argv)
    guard = load_guard()
    try:
        base, head = resolve(guard, args)
    except Exception as exc:  # noqa: BLE001 - report it; this tool never decides CI
        print(f"golden-diff-summary: cannot resolve revisions: {exc}", file=sys.stderr)
        return 2
    meta, collector = collect(guard, base, head)
    if (
        not collector.files
        and not collector.errors
        and not any(meta[k] for k in ("new_suite", "added", "deleted"))
    ):
        text = (
            "## Regression golden changes, by field\n\nNo regression golden changes.\n"
        )
        if args.summary:
            Path(args.summary).write_text(text)
        print(text, end="")
        return 0
    detail_name = os.path.basename(args.detail) if args.detail else None
    summary = render_summary(meta, collector, detail_name, args.max_rows)
    if args.summary:
        Path(args.summary).write_text(summary)
    print(summary, end="")
    if args.detail:
        Path(args.detail).write_text(render_detail(meta, collector))
    return 0


if __name__ == "__main__":
    sys.exit(main())
