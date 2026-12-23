# DP-1 spec examples

Copied from [display-protocol/dp1](https://github.com/display-protocol/dp1) at
`b0ea9c12c8a9d543822dfa33c246547661932f37`, the commit dp1-go pins (`internal/schema/dp1-commit.txt`).
`spec_examples_integration_test.go` publishes every one of them to the feed.

- `*.json` example files are copied byte for byte.
- `*-md-N.json` is the Nth JSON code block of that Markdown document. Where the block elides content
  (`[...]`, comments), the comments are removed, `items` holds one minimal item and `signatures` is empty.
- `rejected/` examples of the spec are in `items-rejected/` and `profiles-rejected/`.

Bump these together with dp1-go.
