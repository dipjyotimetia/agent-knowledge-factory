#!/usr/bin/env bash
# PostToolUse hook: gofmt the Go file Claude just edited, so formatting does
# not depend on Claude remembering to run it. It never blocks the edit.
set -u
file=$(jq -r '.tool_input.file_path // empty' 2>/dev/null) || exit 0
case "$file" in
  *.go) ;;
  *) exit 0 ;;
esac
[ -f "$file" ] || exit 0
gofmt_bin=$(command -v gofmt || echo /usr/local/go/bin/gofmt)
[ -x "$gofmt_bin" ] || exit 0
if ! out=$("$gofmt_bin" -w "$file" 2>&1); then
  # Exit 2 shows the syntax error to Claude without undoing the edit.
  echo "gofmt: $out" >&2
  exit 2
fi
exit 0
