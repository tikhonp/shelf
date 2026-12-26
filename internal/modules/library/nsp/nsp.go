// Package nsp translates Navidrome smart playlists to and from the editor tree.
package nsp

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxBytes, MaxDepth, MaxRules = 100 * 1024, 8, 200

type Field struct {
	Key       string   `json:"key"`
	Type      string   `json:"type"`
	Operators []string `json:"operators"`
}
type Draft struct {
	Name    *string `json:"name,omitempty"`
	Comment *string `json:"comment,omitempty"`
	Public  *bool   `json:"public,omitempty"`
	Root    Node    `json:"root"`
	Sort    string  `json:"sort,omitempty"`
	Order   string  `json:"order,omitempty"`
	Limit   *int    `json:"limit,omitempty"`
}
type Node struct {
	ID       string          `json:"id,omitempty"`
	Group    string          `json:"group,omitempty"`
	Children []Node          `json:"children,omitempty"`
	Field    string          `json:"field,omitempty"`
	Operator string          `json:"operator,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}
type Problem struct {
	Status  string `json:"status"`
	NodeID  string `json:"node_id,omitempty"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

var Sorts = []string{"random", "lastPlayed", "dateAdded", "rating", "playCount", "year"}
var textOps = []string{"is", "isNot", "contains"}
var numOps = []string{"is", "gt", "lt"}
var dayOps = []string{"inTheLast", "notInTheLast"}
var Fields = []Field{
	{"genre", "text", textOps}, {"artist", "text", textOps}, {"album", "text", textOps},
	{"year", "integer", numOps}, {"rating", "integer", numOps}, {"playCount", "integer", numOps},
	{"loved", "boolean", []string{"is"}}, {"lastPlayed", "days", dayOps}, {"dateAdded", "days", dayOps},
}
var fieldByKey = func() map[string]Field {
	fields := make(map[string]Field, len(Fields))
	for _, f := range Fields {
		fields[f.Key], fields[strings.ToLower(f.Key)] = f, f
	}
	return fields
}()

func (p *Problem) Error() string       { return p.Message }
func at(s, id, f, msg string) *Problem { return &Problem{s, id, f, msg} }
func readNode(obj map[string]jsontext.Value, depth int) (n Node, p *Problem) {
	for op, raw := range obj {
		items, m := []map[string]jsontext.Value(nil), map[string]jsontext.Value(nil)
		switch {
		case len(obj) != 1:
			return n, at("unsupported", "", "", "Each rule needs exactly one comparison or group.")
		case (op == "all" || op == "any") && depth > MaxDepth:
			return n, at("unsupported", "", "", "Only eight group levels can be edited.")
		case (op == "all" || op == "any") && (raw.Kind() != '[' || jsonv2.Unmarshal(raw, &items) != nil):
			return n, at("invalid", "", "", "Expected an array of rules.")
		case op == "all" || op == "any":
			n = Node{Group: op, Children: make([]Node, len(items))}
			for i := 0; i < len(items) && p == nil; i++ {
				n.Children[i], p = readNode(items[i], depth+1)
			}
			return n, p
		case raw.Kind() != '{' || jsonv2.Unmarshal(raw, &m) != nil || len(m) == 0:
			return n, at("invalid", "", "", "Missing comparison field.")
		case len(m) != 1:
			return n, at("unsupported", "", "", "Each comparison needs exactly one field.")
		}
		for k, v := range m {
			if f := fieldByKey[k]; f.Key != "" {
				return Node{Field: f.Key, Operator: op, Value: json.RawMessage(v)}, nil
			}
			return n, at("unsupported", "", "", fmt.Sprintf("Unsupported field %q.", k))
		}
	}
	return n, at("invalid", "", "", "Missing comparison.")
}

// Parse decodes a smart playlist without discarding duplicate keys, comments or unknown options.
func Parse(data []byte) (*Draft, *Problem) {
	obj, d := map[string]jsontext.Value(nil), Draft{}
	if len(data) > MaxBytes {
		return nil, at("oversize", "", "", "File exceeds 100 KiB.")
	} else if jsonv2.Unmarshal(data, &obj) != nil || obj == nil {
		switch {
		case !utf8.Valid(data) || bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
			return nil, at("unsupported", "", "", "Only UTF-8 files without a byte order mark can be edited.")
		case jsontext.Value(data).IsValid():
			return nil, at("invalid", "", "", "Expected a playlist object.")
		case jsontext.Value(data).IsValid(jsontext.AllowDuplicateNames(true)):
			return nil, at("unsupported", "", "", "Duplicate keys cannot be edited.")
		case json.Valid(data):
			return nil, at("unsupported", "", "", "Invalid Unicode escape.")
		}
		for i, q := 0, false; i+1 < len(data); i++ {
			if !q && data[i] == '/' && (data[i+1] == '/' || data[i+1] == '*') {
				return nil, at("unsupported", "", "", "Files with JSON comments are read-only.")
			} else if q = q != (data[i] == '"'); q && data[i] == '\\' {
				i++
			}
		}
		return nil, at("invalid", "", "", "Invalid JSON.")
	}
	dsts := map[string]any{"name": &d.Name, "comment": &d.Comment, "public": &d.Public, "limit": &d.Limit, "sort": &d.Sort, "order": &d.Order}
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		v := obj[k]
		if k == "all" || k == "any" {
			continue
		} else if dst := dsts[k]; dst == nil {
			return nil, at("unsupported", "", "", fmt.Sprintf("Unsupported option %q.", k))
		} else if v.Kind() == 'n' || jsonv2.Unmarshal(v, dst) != nil {
			return nil, at("invalid", "", k, "Invalid value for "+k+".")
		} else if (k == "sort" || k == "order") && string(v) == `""` {
			return nil, at("unsupported", "", "", "Empty sort and order settings are read-only.")
		}
		delete(obj, k)
	}
	if len(obj) != 1 {
		return nil, at("invalid", "", "", "Choose exactly one root group, all or any.")
	}
	var p *Problem
	d.Root, p = readNode(obj, 1)
	if p != nil {
		return nil, p
	} else if d.Limit != nil && *d.Limit == 0 {
		return nil, at("unsupported", "", "", "Explicit zero limits are read-only.")
	} else if _, p = render(d, false); p != nil {
		return nil, p
	}
	return &d, nil
}

// Parsing validates the same rules as saving but skips formatting. An existing compact
// file can fit the read limit even when indentation would exceed the write limit.
func render(d Draft, emit bool) ([]byte, *Problem) {
	var buf bytes.Buffer
	var enc *jsontext.Encoder
	var err error
	var walk func(Node, int) *Problem
	var count int
	var scratch [128]byte
	if emit {
		buf.Grow(256)
		enc = jsontext.NewEncoder(&buf, jsontext.WithIndent("  "))
	}
	write := func(ts ...jsontext.Token) {
		for i := 0; enc != nil && err == nil && i < len(ts); i++ {
			err = enc.WriteToken(ts[i])
		}
	}
	walk = func(n Node, depth int) (p *Problem) {
		var tok jsontext.Token
		switch f, v := fieldByKey[n.Field], bytes.TrimSpace(n.Value); {
		case n.Group != "" && depth > MaxDepth:
			return at("unsupported", n.ID, "group", "Only eight group levels can be edited.")
		case n.Group != "" && ((n.Group != "all" && n.Group != "any") || n.Field != "" || n.Operator != "" || n.Value != nil):
			return at("invalid", n.ID, "group", "Choose All or Any.")
		case n.Group != "" && len(n.Children) == 0:
			return at("invalid", n.ID, "group", "Add a rule or remove this group.")
		case n.Group != "":
			write(jsontext.BeginObject, jsontext.String(n.Group), jsontext.BeginArray)
			for i := 0; i < len(n.Children) && p == nil; i++ {
				p = walk(n.Children[i], depth+1)
			}
			write(jsontext.EndArray)
			if depth > 1 {
				write(jsontext.EndObject)
			}
			return p
		case depth == 1 || n.Children != nil:
			return at("invalid", n.ID, "group", "Expected a group.")
		case count >= MaxRules && !emit:
			return at("unsupported", "", "", "Only 200 rules can be edited.")
		case count >= MaxRules:
			return at("invalid", n.ID, "field", "Use at most 200 rules.")
		case f.Key == "" || n.Field != f.Key:
			return at("unsupported", n.ID, "field", "Unsupported field.")
		case !slices.Contains(f.Operators, n.Operator):
			return at("unsupported", n.ID, "operator", fmt.Sprintf("Unsupported comparison %q for %s.", n.Operator, n.Field))
		case len(v) == 0 || string(v) == "null":
			return at("invalid", n.ID, "value", "Enter a value.")
		case f.Type == "text":
			if u, uerr := jsontext.AppendUnquote(scratch[:0], v); uerr == nil && len(bytes.TrimSpace(u)) > 0 {
				if emit {
					tok = jsontext.String(string(u))
				}
			} else if uerr == nil && !emit {
				return at("unsupported", "", "", "Blank text rules are read-only.")
			} else {
				return at("invalid", n.ID, "value", "Enter text.")
			}
		case f.Type == "boolean" && (string(v) == "true" || string(v) == "false"):
			tok = jsontext.Bool(v[0] == 't')
		case f.Type == "boolean":
			return at("invalid", n.ID, "value", "Choose Yes or No.")
		default:
			x, parseErr := strconv.ParseInt(string(v), 10, 32)
			switch {
			case parseErr != nil || string(v) != strconv.FormatInt(x, 10):
				return at("invalid", n.ID, "value", "Enter a whole number.")
			case f.Type == "days" && x < 1:
				return at("invalid", n.ID, "value", "Enter a positive number of days.")
			case f.Key == "rating" && (x < 0 || x > 5):
				return at("invalid", n.ID, "value", "Enter a rating from 0 to 5.")
			case f.Key == "playCount" && x < 0:
				return at("invalid", n.ID, "value", "Enter zero or more plays.")
			}
			tok = jsontext.Int(x)
		}
		count++
		write(jsontext.BeginObject, jsontext.String(n.Operator), jsontext.BeginObject, jsontext.String(n.Field), tok, jsontext.EndObject, jsontext.EndObject)
		return nil
	}
	switch p := walk(d.Root, 1); {
	case p != nil:
		return nil, p
	case d.Sort != "" && !slices.Contains(Sorts, d.Sort):
		return nil, at("unsupported", "", "sort", "Unsupported sort.")
	case d.Order != "" && (d.Sort == "" || d.Sort == "random" || (d.Order != "asc" && d.Order != "desc")):
		return nil, at("unsupported", "", "order", "Unsupported sort order.")
	case d.Limit != nil && (*d.Limit < 1 || *d.Limit > 2147483647):
		return nil, at("invalid", "", "limit", "Enter a positive track limit.")
	}
	if d.Comment != nil {
		write(jsontext.String("comment"), jsontext.String(*d.Comment))
	}
	if d.Limit != nil {
		write(jsontext.String("limit"), jsontext.Int(int64(*d.Limit)))
	}
	if d.Name != nil {
		write(jsontext.String("name"), jsontext.String(*d.Name))
	}
	if d.Order != "" {
		write(jsontext.String("order"), jsontext.String(d.Order))
	}
	if d.Public != nil {
		write(jsontext.String("public"), jsontext.Bool(*d.Public))
	}
	if d.Sort != "" {
		write(jsontext.String("sort"), jsontext.String(d.Sort))
	}
	if write(jsontext.EndObject); err != nil {
		return nil, at("invalid", "", "", "Cannot serialize playlist.")
	}
	return buf.Bytes(), nil
}

// Equivalent compares normalized rules without UI IDs, ignoring the output size limit.
func Equivalent(a, b Draft) bool {
	x, p := render(a, true)
	y, q := render(b, true)
	return p == nil && q == nil && bytes.Equal(x, y)
}
func Encode(d Draft) ([]byte, *Problem) {
	if b, p := render(d, true); p != nil || len(b) <= MaxBytes {
		return b, p
	}
	return nil, at("oversize", "", "", "Output exceeds 100 KiB.")
}
