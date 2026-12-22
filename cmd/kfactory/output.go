package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"
)

// Output formats. Text is for people and may change between releases. JSON is
// one document on one line, for scripts.
const (
	formatText     = "text"
	formatJSON     = "json"
	formatMarkdown = "markdown"
)

func formatFlag(cmd *cobra.Command, p *string) {
	enumFlag(cmd, p, "format", formatText, "output format", formatText, formatJSON)
}

func reportFormatFlag(cmd *cobra.Command, p *string) {
	enumFlag(cmd, p, "format", formatMarkdown, "report format", formatMarkdown, formatJSON)
}

// emit prints v as JSON, or as text: with text when the command has its own
// layout, else with the generic one.
func emit(cmd *cobra.Command, format string, v any, text func(io.Writer) error) error {
	out := cmd.OutOrStdout()
	switch {
	case format == formatJSON:
		return printJSON(out, v)
	case text != nil:
		return text(out)
	default:
		return printText(out, v)
	}
}

func printJSON(out io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = out.Write(append(raw, '\n'))
	return err
}

// writeFile writes to path, readable by its owner only, and reports a failed
// close: a report cut short by a full disk must not look written.
func writeFile(path string, write func(io.Writer) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- operator-chosen output path
	if err != nil {
		return err
	}
	if err := write(file); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// writeReport writes a rendered report to path, or to standard output when
// path is empty.
func writeReport(cmd *cobra.Command, path string, body []byte) error {
	write := func(w io.Writer) error {
		_, err := w.Write(body)
		return err
	}
	if path != "" {
		return writeFile(path, write)
	}
	return write(cmd.OutOrStdout())
}

// printable escapes control and invisible formatting characters. Knowledge,
// gap and feedback text is written by agents and sources, and must not be able
// to move the cursor, recolor the terminal or fake a line of output.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r > 0xffff && unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\U%08x`, r)
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == '\u2028', r == '\u2029':
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// printTable prints rows under a header, aligned. Cells are escaped.
func printTable(out io.Writer, header []string, rows [][]string) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, cell := range row {
			cells[i] = printable(cell)
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	return w.Flush()
}

// field is one member of a JSON object, in the order the value declares it.
type field struct {
	key   string
	value any // string, []any or []field
}

// printText prints the JSON form of v for a person: one "key  value" line per
// member, nested members as "outer.inner", and a list of objects as one block
// per object under its name. It shows what --format json shows.
func printText(out io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tree, err := decodeOrdered(dec)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	textValue(w, "", "", tree)
	return w.Flush()
}

// decodeOrdered reads one JSON value and keeps the order of object members,
// which a map would lose.
func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		object := []field{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			value, err := decodeOrdered(dec)
			if err != nil {
				return nil, err
			}
			object = append(object, field{fmt.Sprint(key), value})
		}
		_, err = dec.Token()
		return object, err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			value, err := decodeOrdered(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err = dec.Token()
		return list, err
	case nil:
		return "-", nil
	}
	return fmt.Sprint(tok), nil
}

func textValue(w io.Writer, indent, key string, value any) {
	switch value := value.(type) {
	case []field:
		if len(value) == 0 && key != "" {
			textLine(w, indent, key, "none")
		}
		for _, f := range value {
			name := f.key
			if key != "" {
				name = key + "." + f.key
			}
			textValue(w, indent, name, f.value)
		}
	case []any:
		if len(value) == 0 {
			textLine(w, indent, key, "none")
			return
		}
		if !slices.ContainsFunc(value, func(v any) bool { _, scalar := v.(string); return !scalar }) {
			items := make([]string, len(value))
			for i, v := range value {
				items[i] = printable(v.(string))
			}
			textLine(w, indent, key, strings.Join(items, ", "))
			return
		}
		for i, v := range value {
			// A line without a tab ends the column block, so each object
			// aligns on its own.
			fmt.Fprintf(w, "%s%s[%d]\n", indent, printable(key), i+1)
			textValue(w, indent+"  ", "", v)
		}
	case string:
		textLine(w, indent, key, printable(value))
	}
}

func textLine(w io.Writer, indent, key, value string) {
	if value == "" {
		value = "-"
	}
	fmt.Fprintf(w, "%s%s\t%s\n", indent, printable(key), value)
}
