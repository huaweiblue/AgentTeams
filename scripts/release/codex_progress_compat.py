#!/usr/bin/env python3
"""Add the Codex process-text msgtype compatibility switch to a pinned checkout.

The Codex Harness image is assembled from an external, pinned checkout.  Until
that repository exposes the switch itself, patch its four process-text sites so
they read AGENTTEAMS_CODEX_PROGRESS_MSGTYPE at runtime and give the finish end
block an empty Matrix mention list.  The default remains m.notice, preserving
Matrix's non-actionable semantics and the existing wire protocol.  Operators can
opt in to m.text for IM clients that only render standard text messages; other
content fields are left untouched.
"""

from __future__ import annotations

import argparse
import re
from pathlib import Path


HELPER_NAME = "_agentteams_progress_msgtype"
HELPER_SOURCE = f'''\n\ndef {HELPER_NAME}():
    import os

    value = os.environ.get("AGENTTEAMS_CODEX_PROGRESS_MSGTYPE", "m.notice").strip().lower()
    if value in ("m.notice", "m.text"):
        return value
    return "m.notice"
'''

_MSG_TYPE_DICT = re.compile(r'(["\']msgtype["\']\s*:\s*)(["\'])m\.notice\2')
_MSG_TYPE_ITEM = re.compile(
    r'(\[\s*(?P<key_quote>["\'])msgtype(?P=key_quote)\s*\]\s*=\s*)'
    r'(?P<value_quote>["\'])m\.notice(?P=value_quote)'
)
_MSG_TYPE_KEYWORD = re.compile(r'(\bmsgtype\s*=\s*)(["\'])m\.notice\2')
_PATTERNS = (_MSG_TYPE_DICT, _MSG_TYPE_ITEM, _MSG_TYPE_KEYWORD)

_FINISH_END_CONTENT = re.compile(
    r'(?P<head>["\']msgtype["\']\s*:\s*(?:["\']m\.notice["\']|'
    + re.escape(HELPER_NAME)
    + r'\(\))\s*,\s*["\']body["\']\s*:\s*text\s*,\s*'
    r'["\']org\.agentteams\.progress_only["\']\s*:\s*True\s*,)'
    r'(?P<mentions>\s*["\']m\.mentions["\']\s*:\s*\{\s*["\']user_ids["\']\s*:\s*\[\s*\]\s*\},)?'
    r'(?P<tail>\s*["\']org\.agentteams\.run["\']\s*:\s*self\._run\(\s*\[\s*\{\s*'
    r'["\']type["\']\s*:\s*["\']end["\'])'
)


class PatchError(RuntimeError):
    """Raised when the pinned Codex source no longer matches the expected shape."""


def ensure_finish_end_mentions(source: str) -> str:
    """Inject an explicit empty mention list into the finish end block."""
    matches = list(_FINISH_END_CONTENT.finditer(source))
    if len(matches) != 1:
        raise PatchError(
            f"expected one finish end block, found {len(matches)}; upstream layout changed"
        )
    match = matches[0]
    if match.group("mentions") is not None:
        return source
    return (
        source[:match.start()]
        + match.group("head")
        + ' "m.mentions": {"user_ids": []},'
        + match.group("tail")
        + source[match.end():]
    )


def patch_source(source: str) -> tuple[str, int]:
    """Rewrite process-text msgtype literals and normalize finish end mentions."""
    patched = ensure_finish_end_mentions(source)
    replaced = 0
    for pattern in _PATTERNS:
        patched, count = pattern.subn(
            lambda match: f"{match.group(1)}{HELPER_NAME}()",
            patched,
        )
        replaced += count

    remaining = any(pattern.search(patched) for pattern in _PATTERNS)
    if remaining:
        raise PatchError("unpatched process-text msgtype literal remains")

    has_helper = re.search(rf"^def {re.escape(HELPER_NAME)}\(", patched, re.MULTILINE)
    if replaced == 0:
        if has_helper:
            return patched, 0
        raise PatchError("no process-text msgtype literals found; upstream layout changed")

    if not has_helper:
        patched = patched.rstrip() + HELPER_SOURCE

    try:
        compile(patched, "<codex tool_progress>", "exec")
    except SyntaxError as error:
        raise PatchError(f"patched source is not valid Python: {error}") from error
    return patched, replaced


def patch_file(path: Path) -> int:
    """Patch ``path`` atomically in place and return the replacement count."""
    source = path.read_text(encoding="utf-8")
    patched, replaced = patch_source(source)
    if patched != source:
        temporary = path.with_suffix(path.suffix + ".tmp")
        temporary.write_text(patched, encoding="utf-8")
        temporary.replace(path)
    return replaced


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("path", type=Path, help="path to agentteams_codex/tool_progress.py")
    args = parser.parse_args(argv)

    try:
        replaced = patch_file(args.path)
    except (OSError, PatchError) as error:
        parser.exit(1, f"codex progress compatibility patch failed: {error}\n")

    print(
        f"codex progress compatibility: patched {replaced} msgtype "
        f"occurrence(s) in {args.path}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
