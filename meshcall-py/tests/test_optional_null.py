from __future__ import annotations

from pydantic import BaseModel


class _QueryRequest(BaseModel):
    cursor: str | None
    note: str | None = None
    limit: int = 20


def test_model_validate_omits_unset_optionals_while_keeping_required_null() -> None:
    req = _QueryRequest.model_validate({"cursor": None})
    assert req.model_dump(mode="json", by_alias=True, exclude_unset=True) == {
        "cursor": None,
    }

    with_note = _QueryRequest.model_validate({"cursor": "c1", "note": "hi", "limit": 5})
    assert with_note.model_dump(mode="json", by_alias=True, exclude_unset=True) == {
        "cursor": "c1",
        "note": "hi",
        "limit": 5,
    }
