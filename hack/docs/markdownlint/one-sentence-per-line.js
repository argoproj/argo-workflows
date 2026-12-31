// Custom markdownlint rule: put each sentence of a paragraph or list item on its own line.
// `markdownlint --fix` splits the lines it flags.
"use strict";

// Pages generated from other files. Splitting a line here would be undone the next time the page is generated.
const generated = /(^|\/)docs\/(README|metrics|new-features|tracing|variable-flow\/variables|workflow-controller-configmap)\.md$/;

// The end of a sentence, then the start of the next one: a capital letter or a code span.
const boundary = /([.!?]["')\]*_]*)[ \t]+(?=["'([*_]*[A-Z`])/g;

// A dot that does not end a sentence: "etc.", "vs.", "e.g.", "i.e.".
const abbreviation = /(^|[^a-z])(etc|vs|([a-z]\.)+[a-z])\.$/i;

// `!!! note "Title"`: the first line of an admonition, which parses as part of the paragraph below it.
const admonitionHeader = /^\s*!!!/;

function splitSentences(line, masked) {
  const prefix = line.match(/^[\s>]*(([-*+]|\d+[.)])\s+)?/)[0];
  const lineBreak = "\n" + prefix.replace(/[^\s>]/g, " ");
  let fixed = "";
  let start = 0;
  for (const match of masked.matchAll(boundary)) {
    if (match.index < prefix.length || abbreviation.test(masked.slice(0, match.index + 1))) {
      continue;
    }
    fixed += line.slice(start, match.index + match[1].length) + lineBreak;
    start = match.index + match[0].length;
  }
  return fixed + line.slice(start);
}

module.exports = {
  names: ["one-sentence-per-line"],
  description: "Each sentence should be on its own line",
  tags: ["sentences"],
  parser: "markdownit",
  function: (params, onError) => {
    if (generated.test(params.name)) {
      return;
    }
    // markdownlint 0.34 and later pass the tokens only in params.parsers; markdownlint-cli 0.33.0 uses markdownlint 0.27
    const { tokens } = params.parsers?.markdownit ?? params;
    tokens.forEach((token, i) => {
      if (token.type !== "inline" || tokens[i - 1].type !== "paragraph_open") {
        return;
      }
      const lines = params.lines.slice(...token.map);
      // hide the punctuation inside code spans and link text
      const masked = lines.join("\n").replace(/`[^`]+`|\[[^\]]*\]/g, (span) => span.replace(/[.!?]/g, "_")).split("\n");
      lines.forEach((line, n) => {
        const fixed = admonitionHeader.test(line) ? line : splitSentences(line, masked[n]);
        if (fixed !== line) {
          const lineNumber = token.map[0] + n + 1;
          onError({ lineNumber, context: line.trim(), fixInfo: { lineNumber, deleteCount: line.length, insertText: fixed } });
        }
      });
    });
  },
};
