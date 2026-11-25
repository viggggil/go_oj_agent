"""Markdown 结构优先切分；保留原文偏移并为章节标题预留向量预算。"""

from __future__ import annotations

import re
from dataclasses import dataclass
from typing import Any

# 为文档标题和最多 128 字符的章节路径预留 embedding 的 512 token 上限。
MAX_TOKENS = 220
OVERLAP_TOKENS = 32
_HEADING = re.compile(r"^ {0,3}(#{1,6})(?:[ \t]+|$)(.*?)\s*$")
_FENCE = re.compile(r"^ {0,3}(`{3,}|~{3,})")
_LIST = re.compile(r"^ {0,3}(?:[-+*]|\d+[.)])[ \t]+")
_QUOTE = re.compile(r"^ {0,3}>[ \t]?")


@dataclass(frozen=True)
class _Block:
    start: int
    end: int
    kind: str
    section: str


def _line_spans(content: str) -> list[tuple[int, int, str]]:
    lines: list[tuple[int, int, str]] = []
    cursor = 0
    for line in content.splitlines(keepends=True):
        end = cursor + len(line)
        lines.append((cursor, end, line))
        cursor = end
    if cursor < len(content):
        lines.append((cursor, len(content), content[cursor:]))
    return lines


def _is_blank(line: str) -> bool:
    return not line.strip()


def _is_structural(line: str) -> bool:
    return bool(
        _HEADING.match(line) or _FENCE.match(line) or _LIST.match(line) or _QUOTE.match(line)
    )


def _section(stack: list[str]) -> str:
    return " > ".join(stack)[:128] if stack else "正文"


def _markdown_blocks(content: str) -> list[_Block]:
    """识别 Markdown 结构块，并为每块记录当前章节路径。"""
    lines = _line_spans(content)
    blocks: list[_Block] = []
    headings: list[str] = []
    index = 0
    while index < len(lines):
        start, end, line = lines[index]
        if _is_blank(line):
            index += 1
            continue

        heading = _HEADING.match(line)
        if heading:
            level = len(heading.group(1))
            title = heading.group(2).strip().rstrip("#").strip() or "未命名章节"
            headings = headings[: level - 1] + [title]
            blocks.append(_Block(start, end, "heading", _section(headings)))
            index += 1
            continue

        fence = _FENCE.match(line)
        if fence:
            marker = fence.group(1)[0]
            marker_len = len(fence.group(1))
            index += 1
            block_end = end
            while index < len(lines):
                _, block_end, candidate = lines[index]
                if re.match(
                    rf"^ {{0,3}}{re.escape(marker)}{{{marker_len},}}[ \t]*$",
                    candidate.rstrip("\r\n"),
                ):
                    index += 1
                    break
                index += 1
            blocks.append(_Block(start, block_end, "fence", _section(headings)))
            continue

        if _LIST.match(line):
            index += 1
            block_end = end
            while index < len(lines):
                next_start, next_end, candidate = lines[index]
                if _is_blank(candidate) or _is_structural(candidate) and not _LIST.match(candidate):
                    break
                if _LIST.match(candidate) or candidate.startswith((" ", "\t")):
                    block_end = next_end
                    index += 1
                    continue
                break
            blocks.append(_Block(start, block_end, "list", _section(headings)))
            continue

        if _QUOTE.match(line):
            index += 1
            block_end = end
            while index < len(lines):
                _, next_end, candidate = lines[index]
                if _is_blank(candidate) or not _QUOTE.match(candidate):
                    break
                block_end = next_end
                index += 1
            blocks.append(_Block(start, block_end, "quote", _section(headings)))
            continue

        # 普通段落：遇到空行或下一个结构块时结束，避免跨章节、代码和列表合并。
        index += 1
        block_end = end
        while index < len(lines):
            _, next_end, candidate = lines[index]
            if _is_blank(candidate) or _is_structural(candidate):
                break
            block_end = next_end
            index += 1
        blocks.append(_Block(start, block_end, "paragraph", _section(headings)))
    return blocks


def _token_offsets(text: str, tokenizer: Any) -> list[tuple[int, int]]:
    encoded = tokenizer(text, add_special_tokens=False, return_offsets_mapping=True)
    return [(int(start), int(end)) for start, end in encoded["offset_mapping"] if end > start]


def split_legacy_document(content, tokenizer):
    """按 tokenizer 偏移切片，保留原文（含代码空白）和章节；不截断长代码。"""
    tokens = tokenizer(content, add_special_tokens=False, return_offsets_mapping=True)[
        "offset_mapping"
    ]
    chunks = []
    offset = 0
    while offset < len(tokens):
        stop = min(offset + 360, len(tokens))
        start_char, end_char = tokens[offset][0], tokens[stop - 1][1]
        # 尽量在当前 token 窗口后半部分的段落/行末切分。
        if stop < len(tokens):
            floor = tokens[offset + 200][0]
            boundary = content.rfind("\n", floor, end_char)
            if boundary >= floor:
                while stop > offset + 200 and tokens[stop - 1][1] > boundary:
                    stop -= 1
                end_char = tokens[stop - 1][1]
        text = content[start_char:end_char]
        headings = [
            line.strip() for line in content[:start_char].splitlines() if line.startswith("#")
        ]
        chunks.append(
            {
                "number": len(chunks),
                "text": text,
                "section": headings[-1][:128] if headings else "正文",
                "start": start_char,
                "end": end_char,
            }
        )
        if stop == len(tokens):
            break
        offset = stop - 48
    return chunks


def split_document(
    content: str, tokenizer: Any, version: str = "markdown-structure-v2"
) -> list[dict[str, Any]]:
    """根据切分版本处理文档；新版本优先保留 Markdown 的结构边界。"""
    if version == "markdown-token-v1":
        return split_legacy_document(content, tokenizer)
    if version != "markdown-structure-v2":
        raise ValueError(f"Unsupported splitter version: {version}")

    blocks = _markdown_blocks(content)
    if not blocks:
        return []

    chunks: list[dict[str, Any]] = []

    def emit(start: int, end: int, section: str) -> None:
        if end <= start:
            return
        chunks.append(
            {
                "number": len(chunks),
                "text": content[start:end],
                "section": section[:128] or "正文",
                "start": start,
                "end": end,
            }
        )

    current_start: int | None = None
    current_end = 0
    current_section = "正文"
    current_tokens = 0

    def flush() -> None:
        nonlocal current_start, current_end, current_section, current_tokens
        if current_start is not None:
            emit(current_start, current_end, current_section)
        current_start = None
        current_end = 0
        current_section = "正文"
        current_tokens = 0

    for block in blocks:
        block_text = content[block.start : block.end]
        block_offsets = _token_offsets(block_text, tokenizer)
        block_tokens = len(block_offsets)

        if block_tokens > MAX_TOKENS:
            flush()
            if not block_offsets:
                emit(block.start, block.end, block.section)
                continue
            cursor = 0
            while cursor < block_tokens:
                stop = min(cursor + MAX_TOKENS, block_tokens)
                start_char = block.start + block_offsets[cursor][0]
                end_char = block.start + block_offsets[stop - 1][1]
                emit(start_char, end_char, block.section)
                if stop == block_tokens:
                    break
                cursor = max(cursor + 1, stop - OVERLAP_TOKENS)
            continue

        if current_start is None:
            current_start, current_end = block.start, block.end
            current_section, current_tokens = block.section, block_tokens
            continue

        # 标题开启新章节；标题自身会与其后内容合并，但不会和上一章节混在一起。
        if block.kind == "heading" or current_tokens + block_tokens > MAX_TOKENS:
            flush()
            current_start, current_end = block.start, block.end
            current_section, current_tokens = block.section, block_tokens
            continue

        current_end = block.end
        current_tokens += block_tokens

    flush()
    return chunks
