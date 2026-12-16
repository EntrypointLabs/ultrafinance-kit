// Reads plain SELECT statements into rows of column name to value that encode straight to JSON, for exports that copy
// a person's rows out of several tables. A JSON column stays JSON, a numeric or network address column becomes text with
// every digit kept and any other bytes become hex, so a caller only lists its statements; each should leave secrets out.

package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/uptrace/bun"
)

// Part is one named SELECT of an export: the name its rows have in the output, the statement and its arguments.
type Part struct {
	Name  string
	Query string
	Args  []any
}

// ReadParts runs every part and returns its rows by name; a part with no rows is an empty list.
func ReadParts(ctx context.Context, db bun.IDB, parts []Part) (map[string][]map[string]any, error) {
	out := make(map[string][]map[string]any, len(parts))
	for _, p := range parts {
		rows := []map[string]any{}
		if err := db.NewRaw(p.Query, p.Args...).Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("postgres: reading %s: %w", p.Name, err)
		}
		for _, row := range rows {
			for column, value := range row {
				row[column] = plainValue(value)
			}
		}
		out[p.Name] = rows
	}
	return out, nil
}

// plainValue makes a database value fit for JSON: a JSON object or list stays JSON, printable text such as a number or an address stays text and any other bytes become hex.
func plainValue(v any) any {
	b, ok := v.([]byte)
	if !ok || len(b) == 0 {
		return v
	}
	switch {
	case (b[0] == '{' || b[0] == '[') && json.Valid(b):
		return json.RawMessage(b)
	case utf8.Valid(b) && strings.IndexFunc(string(b), notPrintable) < 0:
		return string(b)
	}
	return hex.EncodeToString(b)
}

// notPrintable reports whether a character would not show as text.
func notPrintable(r rune) bool {
	return !unicode.IsPrint(r)
}
