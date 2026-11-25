"""RAG Markdown 切分和向量输入上下文的行为测试。"""

from app.rag.clients import chunk_embedding_text
from embedding.splitting import split_document


class CharacterTokenizer:
    def __call__(self, text: str, **_kwargs: object) -> dict[str, list[tuple[int, int]]]:
        return {
            "offset_mapping": [
                (index, index + 1) for index, char in enumerate(text) if not char.isspace()
            ]
        }


def test_structure_split_keeps_sections_and_original_offsets() -> None:
    content = "# 算法\n\n简介。\n\n## 单调队列\n\n- 入队\n- 出队\n\n```go\nfmt.Println(1)\n```\n"

    chunks = split_document(content, CharacterTokenizer())

    assert len(chunks) == 2
    assert chunks[0]["section"] == "算法"
    assert chunks[1]["section"] == "算法 > 单调队列"
    assert all(content[chunk["start"] : chunk["end"]] == chunk["text"] for chunk in chunks)
    assert "```go" in chunks[1]["text"] and "```" in chunks[1]["text"]


def test_long_structural_block_is_split_with_bounded_chunks() -> None:
    content = "# 代码\n\n" + ("x" * 1000)

    chunks = split_document(content, CharacterTokenizer())

    assert len(chunks) > 1
    assert all(sum(not char.isspace() for char in chunk["text"]) <= 220 for chunk in chunks)
    assert all(content[chunk["start"] : chunk["end"]] == chunk["text"] for chunk in chunks)


def test_embedding_text_contains_context_without_changing_chunk_text() -> None:
    chunk = {"text": "复杂度为 O(n)。", "section": "算法 > 单调队列"}

    value = chunk_embedding_text({"title": "滑动窗口", "id": "version-1"}, chunk)

    assert value.startswith("文档标题：滑动窗口\n章节：算法 > 单调队列\n")
    assert value.endswith(chunk["text"])
