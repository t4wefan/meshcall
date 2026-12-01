import assert from "node:assert/strict";
import test from "node:test";

import { InvalidArgumentError, z } from "../src/index.js";
import { validatePayload } from "../src/validation.js";

test("validatePayload normalizes null for optional and default input fields without weakening nullable/required", () => {
  const Item = z.object({
    id: z.string(),
    note: z.string().optional(),
  });
  const Req = z.object({
    cwd: z.string(),
    tag: z.string().optional(),
    limit: z.number().int().default(20),
    cursor: z.string().nullable(),
    hint: z.string().nullish(),
    nested: z.object({ label: z.string().optional() }).optional(),
    items: z.array(Item).optional(),
  });

  // null for .optional(), .default(), nested .optional() -> treated as absent/default.
  assert.deepEqual(
    validatePayload(
      Req,
      {
        cwd: "/tmp",
        tag: null,
        limit: null,
        cursor: null,
        hint: null,
        nested: { label: null },
        items: [{ id: "1", note: null }],
      },
      "request",
    ),
    {
      cwd: "/tmp",
      limit: 20,
      cursor: null,
      hint: null,
      nested: {},
      items: [{ id: "1" }],
    },
  );

  // absent optional & nullish stay undefined; values pass through.
  assert.deepEqual(
    validatePayload(
      Req,
      {
        cwd: "/tmp",
        cursor: "c1",
        tag: "v1",
      },
      "request",
    ),
    {
      cwd: "/tmp",
      tag: "v1",
      limit: 20,
      cursor: "c1",
    },
  );

  // required non-nullable field still rejects null.
  assert.throws(
    () => validatePayload(Req, { cwd: null, cursor: null }, "request"),
    (err: unknown) => err instanceof InvalidArgumentError,
  );

  // required nullable field still rejects absent.
  assert.throws(
    () => validatePayload(Req, { cwd: "/tmp" }, "request"),
    (err: unknown) => err instanceof InvalidArgumentError,
  );

  // wrong type on .optional() still fails.
  assert.throws(
    () => validatePayload(Req, { cwd: "/tmp", cursor: null, tag: 123 }, "request"),
    (err: unknown) => err instanceof InvalidArgumentError,
  );
});
