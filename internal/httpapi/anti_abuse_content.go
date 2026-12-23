package httpapi

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// The input is already json.Valid. Walk its structural bytes once, decoding
// only keys and candidate strings. Unselected subtrees never become a second
// copy of the business DTO. The original bytes go to the strict decoder.
type contentProjection struct {
	data    []byte
	pos     int
	creator bool
}

func (p *contentProjection) space() {
	for p.pos < len(p.data) && p.data[p.pos] <= ' ' {
		p.pos++
	}
}
func (p *contentProjection) quoted(decode bool) string {
	start := p.pos
	p.pos++
	for p.data[p.pos] != '"' {
		if p.data[p.pos] == '\\' {
			p.pos++
		}
		p.pos++
	}
	p.pos++
	if !decode {
		return ""
	}
	var value string
	if err := json.Unmarshal(p.data[start:p.pos], &value); err != nil {
		return ""
	}
	return value
}

// Skip the remaining elements after the array budget is met. Quotes and
// escapes are still significant when locating the matching closing bracket.
func (p *contentProjection) skipArrayTail() {
	depth := 1
	for depth > 0 {
		switch p.data[p.pos] {
		case '"':
			p.quoted(false)
			continue
		case '[':
			depth++
		case ']':
			depth--
		}
		p.pos++
	}
}
func (p *contentProjection) value(key string, budget int, root bool) []string {
	p.space()
	switch p.data[p.pos] {
	case '{':
		return p.object(budget, root)
	case '[':
		p.pos++
		var result []string
		for {
			if len(result) == budget {
				p.skipArrayTail()
				return result
			}
			p.space()
			if p.data[p.pos] == ']' {
				p.pos++
				return result
			}
			if p.data[p.pos] == ',' {
				p.pos++
			}
			result = append(result, p.value(key, budget-len(result), false)...)
		}
	case '"':
		switch key {
		case "body", "bodymarkdown", "content", "message", "title", "summary", "description", "detail", "reason", "name":
			if v := p.quoted(true); v != "" {
				return []string{truncateRunes(v, 20000)}
			}
		default:
			p.quoted(false)
		}
	default:
		n := bytes.IndexAny(p.data[p.pos:], ",]} \t\n\r")
		if n < 0 {
			p.pos = len(p.data)
		} else {
			p.pos += n
		}
	}
	return nil
}
func (p *contentProjection) object(budget int, root bool) []string {
	p.pos++
	var fields map[string][]string
	var kind, avatar, avatarKey string
	malformed := false
	for {
		p.space()
		if p.data[p.pos] == '}' {
			p.pos++
			break
		}
		if p.data[p.pos] == ',' {
			p.pos++
			p.space()
		}
		name := p.quoted(true)
		lower := strings.ToLower(name)
		p.space()
		p.pos++
		p.space()
		if root && p.creator && (lower == "kind" || lower == "avatarfileid") {
			if p.data[p.pos] == '"' {
				v := strings.ToLower(strings.TrimSpace(p.quoted(true)))
				if lower == "kind" {
					kind = v
				} else {
					avatar = v
					if avatarKey == "" || name < avatarKey {
						avatarKey = name
					}
				}
				continue
			}
			if p.data[p.pos] != 'n' {
				malformed = true
			} else if lower == "avatarfileid" {
				avatar = ""
			}
		}
		values := p.value(lower, budget, false)
		if len(values) == 0 {
			delete(fields, name)
			continue
		}
		if fields == nil {
			fields = make(map[string][]string)
		}
		fields[name] = values
	}
	if !malformed && (kind == "team" || kind == "author") && validCatalogPublicID(avatar) {
		if fields == nil {
			fields = make(map[string][]string)
		}
		fields[avatarKey] = []string{"creator-avatar:" + avatar}
	}
	if len(fields) == 0 {
		return nil
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var result []string
	for _, k := range keys {
		values := fields[k]
		result = append(result, values[:min(len(values), budget-len(result))]...)
		if len(result) == budget {
			break
		}
	}
	return result
}
