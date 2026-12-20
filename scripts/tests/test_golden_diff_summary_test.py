import copy
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "golden-diff-summary.py"
_spec = importlib.util.spec_from_file_location("golden_diff_summary", SCRIPT)
gds = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(gds)


def swap(txid, count, quantity="10", pool="BTC.BTC", emit="100"):
    return {
        "type": "swap",
        "id": txid,
        "pool": pool,
        "mode": "EndBlock",
        "emit_asset": f"{emit} THOR.RUNE",
        "streaming_swap_count": count,
        "streaming_swap_quantity": quantity,
    }


def transfer(amount):
    return {
        "type": "transfer",
        "amount": f"{amount}rune",
        "recipient": "tthor1a",
        "sender": "tthor1b",
    }


def block(height, events, txs=()):
    return {
        "header": {"height": height, "app_hash": "0" * 64},
        "begin_block_events": [],
        "end_block_events": list(events),
        "txs": list(txs),
    }


def collect(pairs, touched=()):
    """pairs: [(file, suite, old, new, root)] -> Collector."""
    collector = gds.Collector(touched)
    for file, suite, old, new, root in pairs:
        collector.diff_file(file, suite, old, new, root)
    return collector


def ranked_paths(collector):
    return [g.path for _, g, _ in gds.ranked(collector)]


def flags_of(collector, path):
    for _, g, flags in gds.ranked(collector):
        if g.path == path:
            return flags
    raise KeyError(path)


SSC = "blocks[].end_block_events[type=swap].streaming_swap_count"
AMOUNT = "blocks[].end_block_events[type=transfer].amount"


class DiffTest(unittest.TestCase):
    def streaming_collapse(self):
        """The !4140 shape: counts 1..9 all became "1", while transfer amounts
        drift a little everywhere, as they do in every benign golden update."""
        pairs = []
        for s in range(3):
            old, new = [], []
            for h in range(1, 10):
                old.append(block(h, [swap("A" * 64, str(h)), transfer(1000 + h + s)]))
                new.append(block(h, [swap("A" * 64, "1"), transfer(1001 + h + s)]))
            pairs.append((f"blocks/swaps/s{s}.json", f"swaps/s{s}", old, new, "blocks"))
        return collect(pairs)

    def test_collapse_to_one_ranks_first(self):
        collector = self.streaming_collapse()
        paths = ranked_paths(collector)
        self.assertEqual(paths[0], SSC)
        group = collector.groups[SSC]
        self.assertEqual(group.changed, 24)  # height 1 was already "1"
        self.assertEqual(len(group.files), 3)
        self.assertEqual(len(group.suites), 3)
        self.assertEqual(group.transitions[("2", "1")], 3)
        self.assertTrue(
            any(f.startswith("COLLAPSE→1") for f in flags_of(collector, SSC))
        )
        self.assertTrue("UP" in flags_of(collector, AMOUNT))
        self.assertFalse(any("COLLAPSE" in f for f in flags_of(collector, AMOUNT)))

    def test_majority_collapse_is_flagged_with_share(self):
        old = [block(1, [swap(str(i) * 64, str(c)) for i, c in enumerate("23456789")])]
        new = copy.deepcopy(old)
        events = new[0]["end_block_events"]
        for e in events[:6]:
            e["streaming_swap_count"] = "1"
        events[6]["streaming_swap_count"] = "7"
        events[7]["streaming_swap_count"] = "8"
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertTrue("COLLAPSE→1 75%" in flags_of(collector, SSC))

    def test_uniform_shift_is_not_a_collapse(self):
        old = [block(h, [swap(str(h) * 64, "2")]) for h in range(1, 6)]
        new = [block(h, [swap(str(h) * 64, "3")]) for h in range(1, 6)]
        flags = flags_of(collect([("blocks/a.json", "a", old, new, "blocks")]), SSC)
        self.assertTrue("UNIFORM" in flags)
        self.assertFalse(any("COLLAPSE" in f for f in flags))

    def test_inserted_event_does_not_shift_pairs(self):
        events = [transfer(i) for i in range(1, 6)]
        old = [block(1, events)]
        new = [block(1, [transfer(99)] + events)]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertFalse(AMOUNT in collector.groups)
        group = collector.groups["blocks[].end_block_events[type=transfer]"]
        self.assertEqual((group.added, group.removed), (1, 0))
        self.assertEqual(group.added_values["{…}"], 1)

    def test_reorder_only_is_reported_as_moved(self):
        """The harness compares block events in order (export.go cmp.Diff), so
        two swapped events fail the regression check and must not read as no
        change."""
        a, b = swap("A" * 64, "1"), transfer(5)
        old = [block(1, [a, b])]
        new = [block(1, [b, a])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        moved = [g for g in collector.groups.values() if g.moved]
        self.assertEqual(len(moved), 1)
        self.assertEqual(moved[0].moved, 1)
        self.assertEqual(
            (moved[0].changed, moved[0].added, moved[0].removed), (0, 0, 0)
        )
        self.assertTrue("MOVED×1" in flags_of(collector, moved[0].path))
        meta = {
            "base": "a" * 40,
            "head": "b" * 40,
            "new_suite": [],
            "added": [],
            "deleted": [],
        }
        text = gds.render_summary(meta, collector)
        self.assertFalse("No field changes." in text, text)
        self.assertTrue("1 moved" in text, text)
        self.assertTrue("↕1" in text, text)
        self.assertTrue("Moved:" in gds.render_detail(meta, collector))

    def test_reversed_repeated_events_are_moves_not_changes(self):
        """[1, 2, 3] -> [3, 2, 1]: transfers share one identity, so pairing them
        in order would report 2->3 and 3->2, amounts that never changed."""
        path = "blocks[].end_block_events[type=transfer]"
        old = [block(1, [transfer(1), transfer(2), transfer(3)])]
        new = [block(1, [transfer(3), transfer(2), transfer(1)])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertEqual(list(collector.groups), [path])
        group = collector.groups[path]
        self.assertEqual((group.moved, group.reordered), (2, 0))
        self.assertEqual((group.changed, group.added, group.removed), (0, 0, 0))
        self.assertTrue("MOVED×2" in flags_of(collector, path))
        # A real change beside the reorder is the only one reported.
        new = [block(1, [transfer(3), transfer(2), transfer(9), transfer(1)])]
        old[0]["end_block_events"].append(transfer(4))
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertEqual(collector.groups[path].moved, 2)
        amounts = collector.groups[path + ".amount"]
        self.assertEqual(sum(amounts.transitions.values()), 1)
        self.assertEqual([(o[:1], n[:1]) for o, n in amounts.transitions], [("4", "9")])

    def test_reorder_with_changed_values_is_reported(self):
        """a50d56209c (!4734): two swaps traded places in the queue, so their
        emitted amounts changed too and neither element is identical."""
        a, b = "A" * 64, "B" * 64
        path = "blocks[].end_block_events[type=swap]"
        old = [block(6, [swap(b, "1", emit="10"), swap(a, "1", emit="20")])]
        new = [block(6, [swap(a, "1", emit="11"), swap(b, "1", emit="19")])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        group = collector.groups[path]
        self.assertEqual((group.reordered, group.moved), (1, 0))
        self.assertEqual(group.examples, ["blocks/a.json@h6"])
        self.assertTrue("REORDERED×1" in flags_of(collector, path))
        self.assertEqual(collector.groups[path + ".emit_asset"].changed, 2)
        meta = {
            "base": "a" * 40,
            "head": "b" * 40,
            "new_suite": [],
            "added": [],
            "deleted": [],
        }
        text = gds.render_summary(meta, collector)
        self.assertTrue("1 moved" in text, text)
        self.assertTrue("↕1" in text, text)
        self.assertTrue("REORDERED×1" in text, text)
        self.assertTrue("↕1 reordered" in gds.render_detail(meta, collector))

    def test_changed_values_in_order_are_not_reordered(self):
        """An insertion shifts positions but keeps the relative order, and
        repeated events without an id of their own have no order to lose."""
        a, b, c = "A" * 64, "B" * 64, "C" * 64
        old = [swap(a, "1", emit="10"), transfer(1), transfer(2), swap(b, "1")]
        new = [
            swap(c, "1"),
            transfer(3),
            swap(a, "1", emit="11"),
            transfer(1),
            swap(b, "1", emit="99"),
            transfer(4),
        ]
        collector = collect(
            [("blocks/a.json", "a", [block(1, old)], [block(1, new)], "blocks")]
        )
        self.assertEqual(
            collector.groups["blocks[].end_block_events[type=swap].emit_asset"].changed,
            2,
        )
        self.assertFalse(any(g.reordered or g.moved for g in collector.groups.values()))

    def test_reorder_around_an_unchanged_element_counts_once(self):
        """[A, B, C, D] -> [D, A', B', C']: only D moved."""
        ids = {k: k * 64 for k in "ABCD"}
        old = [block(1, [swap(ids[k], "1") for k in "ABCD"])]
        new = [
            block(
                1,
                [swap(ids["D"], "1")] + [swap(ids[k], "1", emit="7") for k in "ABC"],
            )
        ]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        group = collector.groups["blocks[].end_block_events[type=swap]"]
        self.assertEqual((group.moved, group.reordered), (1, 0))

    def test_insertions_around_repeated_events_are_not_moves(self):
        """[A, B, C] -> [B, C, A, X, B, C] only inserts: SequenceMatcher anchors
        the first B, C and would otherwise leave A on both sides as a move."""
        a, b, c, x = swap("A" * 64, "1"), transfer(1), transfer(2), transfer(3)
        old = [block(1, [a, b, c])]
        new = [block(1, [b, c, a, x, b, c])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertFalse(any(g.moved for g in collector.groups.values()))
        group = collector.groups["blocks[].end_block_events[type=transfer]"]
        self.assertEqual((group.added, group.removed), (3, 0))
        # The reverse is deletion only.
        collector = collect([("blocks/a.json", "a", new, old, "blocks")])
        self.assertFalse(any(g.moved for g in collector.groups.values()))
        group = collector.groups["blocks[].end_block_events[type=transfer]"]
        self.assertEqual((group.added, group.removed), (0, 3))

    def test_regenerated_signature_in_array_is_opaque(self):
        """tx.signatures is an array of strings: a new signature never pairs, so
        it is one removal plus one addition and must still rank as OPAQUE."""

        def signed(sig, amount):
            tx = {
                "hash": "F" * 64,
                "tx": {
                    "body": {
                        "messages": [{"@type": "/types.MsgSend", "amount": amount}]
                    },
                    "signatures": [sig],
                },
            }
            return [block(1, [], txs=[tx])]

        old = signed("a" * 86 + "==", "1")
        new = signed("b" * 86 + "==", "2")
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        sigs = "blocks[].txs[].tx.signatures[]"
        group = collector.groups[sigs]
        self.assertEqual((group.added, group.removed, group.opaque), (1, 1, 2))
        self.assertTrue("OPAQUE" in flags_of(collector, sigs))
        paths = ranked_paths(collector)
        self.assertEqual(paths[-1], sigs)
        self.assertLess(
            paths.index("blocks[].txs[].tx.body.messages[@type=/types.MsgSend].amount"),
            paths.index(sigs),
        )

    def test_lost_signer_address_is_not_opaque(self):
        """A Bech32 signer is long enough to look like a hash, but losing it is
        lost evidence (secured-assets/invalid.json), not a regenerated value."""
        signer = "tthor1zf3gsk7edzwl9syyefvfhle37cjtql35h6k85m"
        evm = "0x" + "aB" * 20
        old = {"voters": [{"id": "A", "signers": [signer, evm], "height": "1"}]}
        new = {"voters": [{"id": "A", "signers": [], "height": "2"}]}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        signers = "export.voters[].signers[]"
        group = collector.groups[signers]
        self.assertEqual((group.removed, group.opaque), (2, 0))
        flags = flags_of(collector, signers)
        self.assertTrue("GONE×2" in flags)
        self.assertFalse("OPAQUE" in flags)
        self.assertEqual(ranked_paths(collector)[0], signers)

    def test_collapsed_id_field_is_flagged(self):
        """Outbounds pair on (type, id, in_tx_id, chain), so blanking every
        in_tx_id arrives as removed plus added elements, not changed values."""

        def outbound(i, in_tx_id):
            return {
                "type": "outbound",
                "id": "0" * 64,
                "in_tx_id": in_tx_id,
                "chain": "BTC",
                "coin": f"{i} BTC.BTC",
            }

        old = [block(1, [outbound(i, "ABCDEF"[i] * 64) for i in range(5)])]
        new = [block(1, [outbound(i, "0" * 64) for i in range(5)])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        path = "blocks[].end_block_events[type=outbound]"
        group = collector.groups[path]
        self.assertEqual((group.added, group.removed, group.changed), (5, 5, 0))
        flags = flags_of(collector, path)
        self.assertTrue(f"COLLAPSE in_tx_id→{'0' * 11}…" in flags, flags)
        self.assertEqual(ranked_paths(collector)[0], path)

        # Ordinary churn: new outbounds for new inbounds is not a collapse.
        new = [block(1, [outbound(i, "123456"[i] * 64) for i in range(5)])]
        churn = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertFalse(any("COLLAPSE" in f for f in flags_of(churn, path)))

    @staticmethod
    def tx_out(in_hash, amount):
        return {
            "chain": "THOR",
            "to_address": "tthor1a",
            "coin": {"asset": "THOR.RUNE", "amount": str(amount)},
            "in_hash": in_hash,
        }

    def test_outbounds_pair_by_inbound(self):
        """a50d56209c (!4734): two outbounds on one chain traded places and
        amounts. Pairing by position showed only two in_hash changes."""
        a, b = "A" * 64, "B" * 64
        old = {"tx_array": [self.tx_out(b, 8174639), self.tx_out(a, 6983821)]}
        new = {"tx_array": [self.tx_out(a, 8174639), self.tx_out(b, 6983821)]}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        self.assertFalse("export.tx_array[].in_hash" in collector.groups)
        group = collector.groups["export.tx_array[].coin.amount"]
        self.assertEqual(
            dict(group.transitions),
            {("8174639", "6983821"): 1, ("6983821", "8174639"): 1},
        )

    def test_blanked_in_hash_still_collapses(self):
        """An outbound whose in_hash changed still pairs by its other id fields,
        so blanked inbounds are a COLLAPSE, not removed plus added elements."""
        old = {"tx_array": [self.tx_out("ABCD"[i] * 64, i) for i in range(4)]}
        new = {"tx_array": [self.tx_out("0" * 64, i) for i in range(5)]}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        path = "export.tx_array[].in_hash"
        self.assertEqual(collector.groups[path].changed, 4)
        flags = flags_of(collector, path)
        self.assertTrue(any(f.startswith("COLLAPSE→0") for f in flags), flags)
        self.assertFalse("OPAQUE" in flags)
        elements = collector.groups["export.tx_array[]"]
        self.assertEqual((elements.added, elements.removed), (1, 0))

    def test_monero_address_and_contract_amount_are_not_opaque(self):
        xmr = "4" + "A" * 94
        amount = "8264411000eth-usdc-0x" + "9" * 40
        self.assertFalse(gds.opaque(xmr))
        self.assertFalse(gds.opaque(amount))
        self.assertFalse(gds.opaque("0x" + "aB" * 20))
        self.assertTrue(gds.opaque("A" * 64))
        self.assertTrue(gds.opaque("A" * 64 + "-0x" + "9" * 40))
        old = {"rows": [{"key": "a", "to_address": xmr, "coin": amount}]}
        new_xmr = "8" + "B" * 94
        new = {"rows": [{"key": "a", "to_address": new_xmr, "coin": "9" + amount}]}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        for field in ("to_address", "coin"):
            self.assertFalse("OPAQUE" in flags_of(collector, f"export.rows[].{field}"))

    def test_solana_address_is_not_opaque_but_blockhash_is(self):
        """Both are 43-44 base58 characters: the field name tells them apart."""
        old_sol = "9V9sN1SyQgHCq9c3tbTRNEwaVRhTJPPZ3KZDtZqepUGK"
        new_sol = "8" + old_sol[1:]
        fields = ("to", "from", "to_address", "blockhash", "proto")
        old = {"rows": [{"key": "a", **{f: old_sol for f in fields}}]}
        new = {"rows": [{"key": "a", **{f: new_sol for f in fields}}]}
        # A key that appears on one side only follows the same rule.
        new["rows"][0]["vault_address"] = new_sol
        new["rows"][0]["last_blockhash"] = new_sol
        collector = collect([("exports/a.json", "a", old, new, "export")])
        for field in fields + ("vault_address", "last_blockhash"):
            with self.subTest(field=field):
                path = f"export.rows[].{field}"
                self.assertEqual(
                    "OPAQUE" in flags_of(collector, path),
                    field in ("blockhash", "proto", "last_blockhash"),
                )
        self.assertEqual(
            set(ranked_paths(collector)[-3:]),
            {f"export.rows[].{f}" for f in ("blockhash", "proto", "last_blockhash")},
        )

    def test_lowercase_txid_is_a_case_change(self):
        """!4728: the over-solvency golden pinned a lowercase TxID."""
        txid = "797AA5882FA23" + "B" * 51
        old = [block(1, [swap(txid.lower(), "1")])]
        new = [block(1, [swap(txid, "1")])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        path = "blocks[].end_block_events[type=swap].id"
        self.assertEqual(collector.groups[path].changed, 1)
        flags = flags_of(collector, path)
        self.assertTrue("CASE×1" in flags)
        self.assertFalse("OPAQUE" in flags)
        self.assertEqual(ranked_paths(collector)[0], path)

    def test_opaque_collapse_zeroed_and_gone_are_not_demoted(self):
        """Hash-valued fields that collapse (e.g. to blank TxID), zero out, or
        vanish must keep their high rank and stay in the top-30 summary table,
        while routine hash regeneration stays demoted."""
        old = {f"k{i}": str(i) for i in range(35)}
        new = {f"k{i}": str(i + 1) for i in range(35)}
        old["collapsed"] = [
            {"key": f"r{i}", "data_hash": "ABCD"[i] * 64} for i in range(4)
        ]
        new["collapsed"] = [{"key": f"r{i}", "data_hash": "0" * 64} for i in range(4)]
        old["zeroed"] = [{"key": f"r{i}", "data_hash": "AB"[i] * 64} for i in range(2)]
        new["zeroed"] = [{"key": f"r{i}", "data_hash": ""} for i in range(2)]
        old["gone"] = [{"key": f"r{i}", "data_hash": "CD"[i] * 64} for i in range(2)]
        new["gone"] = [{"key": f"r{i}"} for i in range(2)]
        old["regen"] = [{"key": f"r{i}", "data_hash": "E" * 64} for i in range(4)]
        new["regen"] = [{"key": f"r{i}", "data_hash": "F" * 64} for i in range(4)]

        collector = collect([("exports/a.json", "a", old, new, "export")])
        paths = ranked_paths(collector)
        collapsed_path = "export.collapsed[].data_hash"
        zeroed_path = "export.zeroed[].data_hash"
        gone_path = "export.gone[].data_hash"
        regen_path = "export.regen[].data_hash"

        self.assertEqual(paths[:3], [collapsed_path, zeroed_path, gone_path])
        self.assertEqual(paths[-1], regen_path)
        self.assertTrue(
            any(f.startswith("COLLAPSE→") for f in flags_of(collector, collapsed_path))
        )
        self.assertFalse("OPAQUE" in flags_of(collector, collapsed_path))
        self.assertTrue("ZEROED" in flags_of(collector, zeroed_path))
        self.assertFalse("OPAQUE" in flags_of(collector, zeroed_path))
        self.assertTrue("GONE×2" in flags_of(collector, gone_path))
        self.assertFalse("OPAQUE" in flags_of(collector, gone_path))
        self.assertTrue("OPAQUE" in flags_of(collector, regen_path))

        meta = {
            "base": "a" * 40,
            "head": "b" * 40,
            "new_suite": [],
            "added": [],
            "deleted": [],
        }
        summary = gds.render_summary(meta, collector)
        self.assertTrue(f"`{collapsed_path}`" in summary, summary)
        self.assertTrue(f"`{zeroed_path}`" in summary, summary)
        self.assertTrue(f"`{gone_path}`" in summary, summary)
        self.assertFalse(f"`{regen_path}`" in summary, summary)

    def test_record_with_new_key_is_removed_and_added(self):
        old = {"app_state": {"thorchain": {"mimirs": [{"key": "A", "value": "1"}]}}}
        new = {"app_state": {"thorchain": {"mimirs": [{"key": "B", "value": "1"}]}}}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        group = collector.groups["export.app_state.thorchain.mimirs[]"]
        self.assertEqual((group.added, group.removed, group.changed), (1, 1, 0))
        self.assertFalse("export.app_state.thorchain.mimirs[].key" in collector.groups)

    def test_records_pair_by_id_fields(self):
        pools = [
            {"asset": "BTC.BTC", "balance_rune": "100"},
            {"asset": "ETH.ETH", "balance_rune": "200"},
        ]
        old = {"app_state": {"thorchain": {"pools": pools}}}
        new = copy.deepcopy(old)
        new["app_state"]["thorchain"]["pools"] = [
            {"asset": "ETH.ETH", "balance_rune": "-5"},
            {"asset": "AVAX.AVAX", "balance_rune": "7"},
            {"asset": "BTC.BTC", "balance_rune": "0"},
        ]
        collector = collect([("exports/a.json", "a", old, new, "export")])
        group = collector.groups["export.app_state.thorchain.pools[].balance_rune"]
        self.assertEqual(dict(group.transitions), {("100", "0"): 1, ("200", "-5"): 1})
        self.assertEqual(group.sign, 1)
        flags = flags_of(collector, group.path)
        self.assertTrue("SIGN×1" in flags)
        self.assertEqual(
            collector.groups["export.app_state.thorchain.pools[]"].added, 1
        )

    def test_zeroed_and_removed_keys(self):
        old = {"rows": [{"amount": "5", "gone": "x"}, {"amount": "7"}]}
        new = {"rows": [{"amount": "0"}, {"amount": "0"}], "c": []}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        self.assertTrue("ZEROED" in flags_of(collector, "export.rows[].amount"))
        gone = collector.groups["export.rows[].gone"]
        self.assertEqual((gone.removed, gone.removed_values["x"]), (1, 1))
        self.assertTrue("GONE×1" in flags_of(collector, "export.rows[].gone"))
        self.assertEqual(collector.groups["export.c"].added_values["[]"], 1)

    def test_pinned_fields_rank_last(self):
        old = [block(h, [transfer(h)]) for h in range(1, 9)]
        new = copy.deepcopy(old)
        for h, b in enumerate(old):
            b["header"]["app_hash"] = f"{h:064X}"
        new[0]["end_block_events"][0]["amount"] = "5rune"
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertEqual(ranked_paths(collector)[-1], "blocks[].header.app_hash")
        self.assertTrue("PINNED" in flags_of(collector, "blocks[].header.app_hash"))

    def test_untouched_suites(self):
        pairs = [
            (
                "blocks/a.json",
                "a",
                [block(1, [transfer(1)])],
                [block(1, [transfer(2)])],
                "blocks",
            ),
            (
                "blocks/b.json",
                "b",
                [block(1, [transfer(1)])],
                [block(1, [transfer(2)])],
                "blocks",
            ),
        ]
        collector = collect(pairs, touched={"a"})
        self.assertTrue("UNTOUCHED 1/2" in flags_of(collector, AMOUNT))

    def test_blocks_carry_height_in_examples(self):
        old = [block(1, [transfer(1)]), block(7, [transfer(1)])]
        new = [block(1, [transfer(1)]), block(7, [transfer(2)])]
        collector = collect([("blocks/a.json", "a", old, new, "blocks")])
        self.assertEqual(collector.groups[AMOUNT].examples, ["blocks/a.json@h7"])

    def test_summary_stays_short(self):
        old = {f"k{i}": str(i) for i in range(400)}
        new = {f"k{i}": str(i + 1) for i in range(400)}
        collector = collect([("exports/a.json", "a", old, new, "export")])
        meta = {
            "base": "a" * 40,
            "head": "b" * 40,
            "new_suite": [],
            "added": [],
            "deleted": [],
        }
        text = gds.render_summary(meta, collector, "detail.md")
        self.assertLessEqual(len(text.splitlines()), 150)
        self.assertTrue("370 more field groups" in text, text)
        self.assertTrue("`detail.md`" in text)
        detail = gds.render_detail(meta, collector)
        self.assertTrue("### 400." in detail)

    def test_table_cells_escape_pipes(self):
        collector = collect(
            [("exports/a.json", "a", {"m": "a|b"}, {"m": "c"}, "export")]
        )
        meta = {
            "base": "a" * 40,
            "head": "b" * 40,
            "new_suite": [],
            "added": [],
            "deleted": [],
        }
        text = gds.render_summary(meta, collector)
        self.assertTrue("a\\|b→c" in text, text)


class GitTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.git("init", "-q")
        self.git("config", "user.email", "test@example.com")
        self.git("config", "user.name", "Test")

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.run(
            ["git", *args], cwd=self.root, check=True, capture_output=True, text=True
        ).stdout.strip()

    def write(self, path, value):
        (self.root / path).parent.mkdir(parents=True, exist_ok=True)
        text = value if isinstance(value, str) else json.dumps(value, indent=2)
        (self.root / path).write_text(text)

    def commit(self, message):
        self.git("add", "-A")
        self.git("commit", "-qm", message)
        return self.git("rev-parse", "HEAD")

    def run_script(self, *args):
        env = {k: v for k, v in os.environ.items() if not k.startswith("CI_")}
        return subprocess.run(
            [sys.executable, str(SCRIPT), *args],
            cwd=self.root,
            env=env,
            capture_output=True,
            text=True,
        )

    def test_end_to_end(self):
        old_blocks = [block(h, [swap("A" * 64, str(h))]) for h in range(1, 7)]
        self.write("test/regression/suites/swaps/s.yaml", "type: env\n")
        self.write("test/regression/mnt/blocks/swaps/s.json", old_blocks)
        self.write(
            "test/regression/mnt/exports/swaps/s.json", {"app_state": {"x": "1"}}
        )
        self.write(
            "test/regression/mnt/exports/old/gone.json", {"old": list(range(50))}
        )
        base = self.commit("base")

        new_blocks = [block(h, [swap("A" * 64, "1")]) for h in range(1, 7)]
        self.write("test/regression/mnt/blocks/swaps/s.json", new_blocks)
        self.write(
            "test/regression/mnt/exports/swaps/s.json", {"app_state": {"x": "2"}}
        )
        (self.root / "test/regression/mnt/exports/old/gone.json").unlink()
        self.write("test/regression/suites/new/n.yaml", "type: env\n")
        self.write("test/regression/mnt/exports/new/n.json", {"new": "suite"})
        self.write("test/regression/mnt/exports/broken/b.json", "{")
        self.write("x/unrelated.go", "package x\n")
        head = self.commit("change")

        detail = self.root / "detail.md"
        summary = self.root / "summary.md"
        result = self.run_script(
            base, head, "--detail", str(detail), "--summary", str(summary)
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        out = result.stdout
        self.assertEqual(summary.read_text(), out)
        self.assertTrue("2 golden files diffed in 1 suites" in out, out)
        self.assertTrue(f"| 1 | `{SSC}` | 5 |" in out, out)
        self.assertTrue("COLLAPSE→1" in out, out)
        self.assertTrue("Added with a new suite (not diffed): 1 file(s)" in out, out)
        self.assertTrue(
            "Added for an existing suite (not diffed): 1 file(s)" in out, out
        )
        self.assertTrue("Deleted: 1 file(s)" in out, out)
        self.assertTrue("`detail.md`" in out, out)
        self.assertTrue("blocks/swaps/s.json@h2" in detail.read_text())

    def test_no_arguments_diff_from_merge_base(self):
        """The command REVIEW.md documents: with no arguments the base is the
        merge base with origin/develop, so goldens develop changed after the
        branch diverged are not attributed to the branch."""
        self.write("test/regression/mnt/exports/a/mine.json", {"v": "1"})
        self.write("test/regression/mnt/exports/b/theirs.json", {"v": "1"})
        fork = self.commit("base")
        self.write("test/regression/mnt/exports/b/theirs.json", {"v": "develop"})
        self.git("update-ref", "refs/remotes/origin/develop", self.commit("develop"))
        self.git("checkout", "-q", "-b", "branch", fork)
        self.write("test/regression/mnt/exports/a/mine.json", {"v": "branch"})
        self.commit("branch")

        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(f"`{fork[:12]}.." in result.stdout, result.stdout)
        self.assertTrue("1 golden files diffed in 1 suites" in result.stdout)
        self.assertTrue("`export.v`" in result.stdout, result.stdout)
        self.assertTrue("develop→branch" not in result.stdout, result.stdout)

    def test_no_golden_changes(self):
        self.write("x/a.go", "package x\n")
        base = self.commit("base")
        self.write("x/a.go", "package x // changed\n")
        head = self.commit("change")
        result = self.run_script(base, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue("No regression golden changes." in result.stdout, result.stdout)

    def test_unparseable_golden_is_reported(self):
        self.write("test/regression/mnt/exports/a/b.json", "{}")
        base = self.commit("base")
        self.write("test/regression/mnt/exports/a/b.json", "{")
        head = self.commit("change")
        result = self.run_script(base, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue("Could not parse: 1 file(s)" in result.stdout, result.stdout)

    def test_bad_revision_exits_nonzero(self):
        self.write("x/a.go", "package x\n")
        self.commit("base")
        result = self.run_script("nope", "HEAD")
        self.assertEqual(result.returncode, 2)
        self.assertTrue("cannot resolve revisions" in result.stderr, result.stderr)

    def test_spurious_rename_is_split_into_deleted_and_added(self):
        """Git -M -l0 pairs a deleted export with a newly added one when both
        share genesis boilerplate; collect() must not diff unrelated goldens."""
        shared = {f"k{i}": str(i) for i in range(40)}
        old_export = {**shared, "only_old": "1"}
        new_export = {**shared, "only_new": "2"}
        self.write("test/regression/suites/ragnarok/ragnarok.yaml", "type: env\n")
        self.write("test/regression/mnt/exports/ragnarok/ragnarok.json", old_export)
        base = self.commit("base")

        self.git(
            "mv",
            "test/regression/suites/ragnarok/ragnarok.yaml",
            "test/regression/suites/ragnarok/ragnarok.yaml.disabled",
        )
        (self.root / "test/regression/mnt/exports/ragnarok/ragnarok.json").unlink()
        self.write("test/regression/suites/adv/new.yaml", "type: tx\n")
        self.write("test/regression/mnt/exports/adv/new.json", new_export)
        head = self.commit("delete and add")

        status = self.git("diff", "-M", "-l0", "--name-status", base, head)
        self.assertTrue(
            "exports/ragnarok/ragnarok.json" in status and "\tR" in f"\t{status}",
            status,
        )

        result = self.run_script(base, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        out = result.stdout
        self.assertTrue("0 golden files diffed" in out, out)
        self.assertTrue("No field changes." in out, out)
        self.assertTrue(
            "Added with a new suite (not diffed): 1 file(s): "
            "`test/regression/mnt/exports/adv/new.json`." in out,
            out,
        )
        self.assertTrue(
            "Deleted: 1 file(s): "
            "`test/regression/mnt/exports/ragnarok/ragnarok.json`." in out,
            out,
        )

    def test_suite_rename_still_diffs_its_golden(self):
        """When a suite and its golden are renamed together, keep diffing them."""
        shared = {f"k{i}": str(i) for i in range(40)}
        self.write("test/regression/suites/a/old.yaml", "type: env\nkey: val\n")
        self.write("test/regression/mnt/exports/a/old.json", {**shared, "v": "1"})
        base = self.commit("base")

        self.git(
            "mv",
            "test/regression/suites/a/old.yaml",
            "test/regression/suites/a/new.yaml",
        )
        self.git(
            "mv",
            "test/regression/mnt/exports/a/old.json",
            "test/regression/mnt/exports/a/new.json",
        )
        self.write("test/regression/mnt/exports/a/new.json", {**shared, "v": "2"})
        head = self.commit("rename suite")

        result = self.run_script(base, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        out = result.stdout
        self.assertTrue("1 golden files diffed in 1 suites" in out, out)
        self.assertTrue("`export.v`" in out, out)
        self.assertFalse("Deleted:" in out, out)
        self.assertFalse("Added" in out, out)

    def test_golden_renamed_outside_goldens_is_deleted(self):
        self.write("test/regression/mnt/exports/a/old.json", {"v": "1"})
        base = self.commit("base")
        self.git(
            "mv",
            "test/regression/mnt/exports/a/old.json",
            "test/regression/mnt/exports/a/old.json.bak",
        )
        head = self.commit("rename outside goldens")

        result = self.run_script(base, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        out = result.stdout
        self.assertTrue("0 golden files diffed" in out, out)
        self.assertTrue(
            "Deleted: 1 file(s): `test/regression/mnt/exports/a/old.json`." in out,
            out,
        )


if __name__ == "__main__":
    unittest.main()
