#!/usr/bin/env python3

import importlib.util
import os
import unittest
from pathlib import Path
from unittest import mock


SCRIPT = Path(__file__).resolve().parents[1] / "release" / "codex_progress_compat.py"
SPEC = importlib.util.spec_from_file_location("codex_progress_compat", SCRIPT)
assert SPEC and SPEC.loader
codex_progress_compat = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(codex_progress_compat)


SAMPLE_SOURCE = '''
def _publish_text(body, streaming):
    content = {
        "msgtype": "m.notice",
        "body": body,
        "org.agentteams.progress_only": True,
        "m.mentions": {"user_ids": []},
    }
    if streaming:
        content["m.new_content"] = {
            "msgtype": "m.notice",
            "body": body,
            "org.agentteams.progress_only": True,
        }
    return content


def _send_ack():
    return {"msgtype": "m.notice", "body": "ack", "org.agentteams.progress_only": True}


class _Progress:
    def _run(self, blocks, supplement):
        return {"blocks": blocks}

    def finish(self):
        text = "done"
        return {
            "msgtype": "m.notice", "body": text, "org.agentteams.progress_only": True,
            "org.agentteams.run": self._run(
                [{"type": "end", "kind": "completed", "title": text}], None
            ),
        }


def commentary():
    return {"msgtype": "m.notice", "body": "thinking", "org.agentteams.progress_only": True}


def keep_unrelated_notice():
    return {"label": "m.notice"}
'''


class CodexProgressCompatTest(unittest.TestCase):
    def _load_patched_module(self, source: str) -> tuple[dict[str, object], int]:
        patched, replaced = codex_progress_compat.patch_source(source)
        namespace: dict[str, object] = {}
        exec(patched, namespace)
        return namespace, replaced

    def test_patches_all_progress_sites_and_keeps_other_fields(self):
        namespace, replaced = self._load_patched_module(SAMPLE_SOURCE)

        self.assertEqual(replaced, 5)
        with mock.patch.dict(os.environ, {}, clear=True):
            content = namespace["_publish_text"]("hello", True)
        self.assertEqual(content["msgtype"], "m.notice")
        self.assertEqual(content["m.new_content"]["msgtype"], "m.notice")
        self.assertEqual(content["body"], "hello")
        self.assertEqual(content["m.mentions"], {"user_ids": []})
        self.assertIs(content["org.agentteams.progress_only"], True)
        finish = namespace["_Progress"]().finish()
        self.assertEqual(finish["msgtype"], "m.notice")
        self.assertEqual(finish["m.mentions"], {"user_ids": []})
        self.assertEqual(
            finish["org.agentteams.run"]["blocks"],
            [{"type": "end", "kind": "completed", "title": "done"}],
        )
        self.assertNotIn("m.mentions", namespace["_send_ack"]())
        self.assertEqual(namespace["keep_unrelated_notice"](), {"label": "m.notice"})

    def test_env_switches_outer_and_replace_msgtype_to_text(self):
        namespace, _ = self._load_patched_module(SAMPLE_SOURCE)

        with mock.patch.dict(
            os.environ,
            {"AGENTTEAMS_CODEX_PROGRESS_MSGTYPE": " m.text "},
            clear=True,
        ):
            content = namespace["_publish_text"]("hello", True)
            self.assertEqual(content["msgtype"], "m.text")
            self.assertEqual(content["m.new_content"]["msgtype"], "m.text")
            self.assertEqual(namespace["_send_ack"]()["msgtype"], "m.text")
            self.assertEqual(namespace["_Progress"]().finish()["msgtype"], "m.text")
            self.assertEqual(namespace["commentary"]()["msgtype"], "m.text")

    def test_finish_end_gets_empty_mentions_in_text_mode(self):
        namespace, _ = self._load_patched_module(SAMPLE_SOURCE)

        with mock.patch.dict(
            os.environ,
            {"AGENTTEAMS_CODEX_PROGRESS_MSGTYPE": "m.text"},
            clear=True,
        ):
            finish = namespace["_Progress"]().finish()

        self.assertEqual(finish["msgtype"], "m.text")
        self.assertEqual(finish["m.mentions"], {"user_ids": []})
        self.assertEqual(
            finish["org.agentteams.run"]["blocks"],
            [{"type": "end", "kind": "completed", "title": "done"}],
        )

    def test_invalid_env_value_falls_back_to_notice(self):
        namespace, _ = self._load_patched_module(SAMPLE_SOURCE)

        with mock.patch.dict(
            os.environ,
            {"AGENTTEAMS_CODEX_PROGRESS_MSGTYPE": "m.image"},
            clear=True,
        ):
            self.assertEqual(namespace["commentary"]()["msgtype"], "m.notice")

    def test_patch_is_idempotent(self):
        patched, first_count = codex_progress_compat.patch_source(SAMPLE_SOURCE)
        patched_again, second_count = codex_progress_compat.patch_source(patched)

        self.assertEqual(first_count, 5)
        self.assertEqual(second_count, 0)
        self.assertEqual(patched_again, patched)

    def test_patches_item_assignment_and_keyword_call(self):
        source = '''
def build(content):
    content["msgtype"] = "m.notice"
    return dict(msgtype="m.notice", body="body")


class _Finish:
    def _run(self, blocks, supplement):
        return {"blocks": blocks}

    def finish(self):
        return {
            "msgtype": "m.notice", "body": text, "org.agentteams.progress_only": True,
            "org.agentteams.run": self._run([{"type": "end", "kind": "completed", "title": text}], None),
        }
'''
        namespace, replaced = self._load_patched_module(source)

        self.assertEqual(replaced, 3)
        with mock.patch.dict(
            os.environ,
            {"AGENTTEAMS_CODEX_PROGRESS_MSGTYPE": "m.text"},
            clear=True,
        ):
            content = {}
            self.assertEqual(namespace["build"](content), {"msgtype": "m.text", "body": "body"})
            self.assertEqual(content["msgtype"], "m.text")

    def test_missing_expected_literals_fails_closed(self):
        with self.assertRaises(codex_progress_compat.PatchError):
            codex_progress_compat.patch_source("def helper():\n    return 'm.text'\n")
        with self.assertRaises(codex_progress_compat.PatchError):
            codex_progress_compat.patch_source(
                'def build():\n    return {"msgtype": "m.notice", "body": "x"}\n'
            )

    def test_patch_file_writes_changed_file_once(self):
        from tempfile import TemporaryDirectory

        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "tool_progress.py"
            path.write_text(SAMPLE_SOURCE, encoding="utf-8")

            self.assertEqual(codex_progress_compat.patch_file(path), 5)
            patched = path.read_text(encoding="utf-8")
            self.assertIn("def _agentteams_progress_msgtype():", patched)
            self.assertNotIn('"msgtype": "m.notice"', patched)
            self.assertEqual(codex_progress_compat.patch_file(path), 0)


if __name__ == "__main__":
    unittest.main()
