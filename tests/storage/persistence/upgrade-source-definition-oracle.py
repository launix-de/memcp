#!/usr/bin/env python3
# Copyright (C) 2026 Carl-Philip Haensch
# SPDX-License-Identifier: GPL-3.0-or-later
"""Finite synthetic fixture oracle. No transport, database or source execution."""
import json, pathlib, re, sys
HERE = pathlib.Path(__file__).resolve().parent
SPEC = json.loads((HERE / "upgrade-source-definition-expect.json").read_text())

def exact(a, b):
    return json.dumps(a, sort_keys=True, ensure_ascii=False) == json.dumps(b, sort_keys=True, ensure_ascii=False)

def rows(document, changed=False):
    assert type(document) is list and len(document) == len(SPEC["objects"]), "complete declaration set"
    ids = []
    for got, want in zip(document, SPEC["objects"]):
        assert type(got) is list and len(got) == 5, "complete declaration row"
        assert exact(got[:2], [want["name"], want["kind"]]), "name and kind"
        assert type(got[2]) is int and got[2] > 0, "real numeric compatibility identity"
        assert exact(got[4], want["after" if changed else "before"]), "complete typed result"
        ids.append(got[2])
    assert len(set(ids)) == len(ids), "distinct actual display slots"

def epochs(document, initial=False):
    assert type(document) is list and len(document) == len(SPEC["objects"]), "complete epoch set"
    seen = []
    for got, want in zip(document, SPEC["objects"]):
        assert type(got) is list and len(got) == 4 and exact(got[:2], [want["name"], want["kind"]])
        if initial and want["kind"] != "V":
            assert got[2:] == [None, None], "historical read must not adopt identity"
        else:
            assert type(got[2]) is str and re.fullmatch(r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}", got[2]), "actual durable UUIDv4"
            ref = got[3]
            assert type(ref) is list and len(ref) == 3 and all(type(x) is str and x for x in ref), "complete actual display slot reference"
            assert re.fullmatch(r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}", ref[0]), "actual allocator table identity"
            assert ref[1] == "memcp-tests", "original slot database"
            fields = json.loads(ref[2])
            expected_key = (["view", want["name"]] if want["kind"] == "V"
                            else ["source", want["kind"], want["name"]])
            assert exact(fields, expected_key), "actual original legacy display slot"
            assert ref[2] == json.dumps(fields, separators=(",", ":"), ensure_ascii=False), "canonical actual display key"
            seen.append(got[2])
    assert len(set(seen)) == len(seen), "distinct actual declaration UUIDs"

mode, actual_path, *reference_paths = sys.argv[1:]
actual = json.loads(pathlib.Path(actual_path).read_text())
if mode == "true":
    assert actual is True
elif mode == "old":
    rows(actual)
    assert actual[4][3] == [], "genuine native bare procedure signature"
    assert actual[0][3][0] == "__tsql_procedure_declaration" and type(actual[0][3][1]) is int and actual[0][3][1] == 1, "genuine old numeric procedure envelope"
    for copied, original in [(5, 1), (6, 2), (7, 3)]:
        assert exact(actual[copied][3], actual[original][3]), "actual predecessor function signature copied unchanged"
elif mode == "same":
    rows(actual)
    reference = json.loads(pathlib.Path(reference_paths[0]).read_text())
    assert exact(actual, reference), "whole OLD reference before candidate effects"
elif mode in ("adopted", "altered"):
    rows(actual, mode == "altered")
    reference = json.loads(pathlib.Path(reference_paths[0]).read_text())
    identities = json.loads(pathlib.Path(reference_paths[1]).read_text())
    epochs(identities)
    for got, before, identity in zip(actual, reference, identities):
        assert exact(got[:3], before[:3]), "original numeric identity retained"
        if got[1] != "V":
            value = got[3]
            assert type(value) is list and len(value) == 8
            assert exact(value[:3], ["__tsql_object_declaration", "2", "definition_id"])
            assert exact(value[4:7:2], ["display_reference", "parameters"])
            assert exact(value[3], identity[2]) and exact(value[5], identity[3]), "actual stored identity/reference"
            if mode == "adopted":
                assert exact(value[7], before[3]), "historical inner declaration preserved by adoption"
        elif mode == "adopted":
            assert exact(got[3], before[3]), "historical view source retained"
elif mode == "epochs-initial":
    epochs(actual, True)
elif mode == "epochs-initial-same":
    epochs(actual, True)
    assert exact(actual, json.loads(pathlib.Path(reference_paths[0]).read_text())), "readonly initial epoch snapshot is unchanged"
elif mode == "epochs-adopted":
    epochs(actual)
    initial = json.loads(pathlib.Path(reference_paths[0]).read_text())
    epochs(initial, True)
    for got, captured, want in zip(actual, initial, SPEC["objects"]):
        if want["kind"] == "V":
            assert exact(got, captured), "explicit adoption preserves the real bootstrap view identity/reference"
elif mode == "epochs-current":
    epochs(actual)
elif mode == "epochs-same":
    epochs(actual)
    assert exact(actual, json.loads(pathlib.Path(reference_paths[0]).read_text())), "UUID and original display reference preserved across ALTER/restart"
else:
    raise ValueError("unknown finite assertion mode")
print("SOURCE_DEFINITION_ORACLE_PASS " + mode)
