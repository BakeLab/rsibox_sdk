#!/usr/bin/env node
/**
 * Deterministic generator for python/rsibox/_types.py from openapi/rsibox.openapi.yaml.
 * Targets Python 3.11+ stdlib only (TypedDict, NotRequired, StrEnum, Literal).
 */
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(__dirname, "..");
const require = createRequire(path.join(root, "typescript", "package.json"));
const YAML = require("yaml");

const specPath = path.join(root, "openapi", "rsibox.openapi.yaml");
const outPath = path.join(root, "python", "rsibox", "_types.py");

const PY_KEYWORDS = new Set([
  "False", "None", "True", "and", "as", "assert", "async", "await", "break",
  "class", "continue", "def", "del", "elif", "else", "except", "finally",
  "for", "from", "global", "if", "import", "in", "is", "lambda", "nonlocal",
  "not", "or", "pass", "raise", "return", "try", "while", "with", "yield",
]);

const spec = YAML.parse(fs.readFileSync(specPath, "utf8"));
const schemas = spec.components?.schemas ?? {};

function refName(ref) {
  return ref.split("/").pop();
}

function pyType(schema) {
  if (!schema) return "Any";
  let base;
  if (schema.$ref) {
    base = refName(schema.$ref);
  } else if (Array.isArray(schema.allOf) && schema.allOf.length === 1) {
    base = pyType(schema.allOf[0]);
  } else if (schema.enum) {
    base = `Literal[${schema.enum.map((v) => JSON.stringify(v)).join(", ")}]`;
  } else if (schema.type === "string") {
    base = "str";
  } else if (schema.type === "integer") {
    base = "int";
  } else if (schema.type === "number") {
    base = "float";
  } else if (schema.type === "boolean") {
    base = "bool";
  } else if (schema.type === "array") {
    base = `list[${pyType(schema.items)}]`;
  } else if (schema.type === "object") {
    if (schema.additionalProperties && typeof schema.additionalProperties === "object") {
      base = `dict[str, ${pyType(schema.additionalProperties)}]`;
    } else {
      base = "dict[str, Any]";
    }
  } else {
    base = "Any";
  }
  return schema.nullable ? `${base} | None` : base;
}

function enumMemberName(value) {
  return value.replace(/[^A-Za-z0-9]+/g, "_").toLowerCase();
}

const bodyLines = [];
const exports = [];

for (const [name, schema] of Object.entries(schemas)) {
  exports.push(name);
  if (schema.type === "string" && Array.isArray(schema.enum)) {
    bodyLines.push("");
    bodyLines.push(`class ${name}(StrEnum):`);
    for (const val of schema.enum) {
      bodyLines.push(`    ${enumMemberName(val)} = ${JSON.stringify(val)}`);
    }
    if (schema["x-terminal-values"]) {
      const terminal = schema["x-terminal-values"];
      if (!Array.isArray(terminal) || terminal.some((value) => !schema.enum.includes(value))) {
        throw new Error(`Invalid terminal values for ${name}`);
      }
      bodyLines.push("", "    @property", "    def terminal(self) -> bool:");
      bodyLines.push(`        return self in (${terminal.map((value) => `${name}.${enumMemberName(value)}`).join(", ")},)`);
    }
    bodyLines.push("");
    continue;
  }

  if (schema.type === "object" && schema.properties) {
    const required = new Set(schema.required ?? []);
    const entries = Object.entries(schema.properties);
    const hasKeyword = entries.some(([k]) => PY_KEYWORDS.has(k) || !/^[A-Za-z_][A-Za-z0-9_]*$/.test(k));

    bodyLines.push("");
    if (hasKeyword) {
      bodyLines.push(`${name} = TypedDict(`);
      bodyLines.push(`    ${JSON.stringify(name)},`);
      bodyLines.push("    {");
      for (const [prop, propSchema] of entries) {
        const t = pyType(propSchema);
        const wrapped = required.has(prop) ? t : `NotRequired[${t}]`;
        bodyLines.push(`        ${JSON.stringify(prop)}: ${wrapped},`);
      }
      bodyLines.push("    },");
      bodyLines.push(")");
    } else {
      bodyLines.push(`class ${name}(TypedDict):`);
      if (entries.length === 0) {
        bodyLines.push("    pass");
      } else {
        for (const [prop, propSchema] of entries) {
          const t = pyType(propSchema);
          const wrapped = required.has(prop) ? t : `NotRequired[${t}]`;
          bodyLines.push(`    ${prop}: ${wrapped}`);
        }
      }
    }
    bodyLines.push("");
    continue;
  }

  bodyLines.push("");
  bodyLines.push(`${name} = ${pyType(schema)}`);
  bodyLines.push("");
}

const bodyText = bodyLines.join("\n");
const typingImports = ["Any", "Literal", "NotRequired", "TypedDict"].filter((sym) =>
  new RegExp(`\\b${sym}\\b`).test(bodyText),
);

const lines = [
  '"""Generated Python 3.11+ wire types from openapi/rsibox.openapi.yaml.',
  "",
  "Do not edit manually; run scripts/generate.sh.",
  '"""',
  "",
  "from __future__ import annotations",
  "",
  ...(bodyText.includes("(StrEnum)") ? ["from enum import StrEnum"] : []),
  ...(typingImports.length ? [`from typing import ${typingImports.join(", ")}`] : []),
  "",
  ...bodyLines,
];

lines.push("");
lines.push("__all__ = [");
for (const name of exports) {
  lines.push(`    ${JSON.stringify(name)},`);
}
lines.push("]");
lines.push("");

fs.mkdirSync(path.dirname(outPath), { recursive: true });
fs.writeFileSync(outPath, lines.join("\n"), "utf8");
console.log(`Generated ${path.relative(root, outPath)} (${exports.length} types)`);
