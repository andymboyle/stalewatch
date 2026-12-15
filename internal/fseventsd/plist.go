// plist.go parses the old-style (NeXTSTEP) property-list text that fseventsd
// writes into its unified-log state records, for example:
//
//	{
//	    "num_clients" = 64;
//	    clients = ( { "client_pid" = 703; "path_table" = ( "/" ); } );
//	}
//
// Only the subset fseventsd uses is supported: dictionaries, arrays, quoted
// strings and bare tokens. Every scalar comes back as a Go string; callers convert
// numbers with the helpers in parse.go. Kept separate from parse.go so the record
// splitter and the value grammar can be tested and rewritten independently.
package fseventsd

import (
	"fmt"
	"strings"
)

// plistParser is a single-pass recursive-descent parser over the record body.
type plistParser struct {
	src string
	pos int
}

// parsePlist parses one value (normally a dictionary) and returns
// map[string]any / []any / string values.
func parsePlist(src string) (any, error) {
	p := &plistParser{src: src}
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("plist: trailing data at offset %d", p.pos)
	}
	return v, nil
}

func (p *plistParser) skipSpace() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *plistParser) value() (any, error) {
	p.skipSpace()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("plist: unexpected end of input")
	}
	switch p.src[p.pos] {
	case '{':
		return p.dict()
	case '(':
		return p.array()
	case '"':
		return p.quoted()
	default:
		return p.bare()
	}
}

func (p *plistParser) dict() (any, error) {
	p.pos++ // consume '{'
	out := map[string]any{}
	for {
		p.skipSpace()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("plist: unterminated dictionary")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		keyVal, err := p.value()
		if err != nil {
			return nil, err
		}
		key, ok := keyVal.(string)
		if !ok {
			return nil, fmt.Errorf("plist: dictionary key at offset %d is not a string", p.pos)
		}
		if err := p.expect('='); err != nil {
			return nil, err
		}
		val, err := p.value()
		if err != nil {
			return nil, err
		}
		if err := p.expect(';'); err != nil {
			return nil, err
		}
		out[key] = val
	}
}

func (p *plistParser) array() (any, error) {
	p.pos++ // consume '('
	out := []any{}
	for {
		p.skipSpace()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("plist: unterminated array")
		}
		if p.src[p.pos] == ')' {
			p.pos++
			return out, nil
		}
		val, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		p.skipSpace()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
		}
	}
}

func (p *plistParser) quoted() (any, error) {
	p.pos++ // consume opening quote
	var b strings.Builder
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		switch c {
		case '"':
			p.pos++
			return b.String(), nil
		case '\\':
			if p.pos+1 >= len(p.src) {
				return nil, fmt.Errorf("plist: dangling escape")
			}
			next := p.src[p.pos+1]
			switch next {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(next)
			}
			p.pos += 2
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return nil, fmt.Errorf("plist: unterminated string")
}

// bare reads an unquoted token such as clients, fseventsd or 1516578555.
func (p *plistParser) bare() (any, error) {
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '=' || c == ';' || c == ',' || c == ')' || c == '}' || c == '{' || c == '(' || c == '"' {
			break
		}
		p.pos++
	}
	if p.pos == start {
		return nil, fmt.Errorf("plist: unexpected %q at offset %d", p.src[p.pos], p.pos)
	}
	return p.src[start:p.pos], nil
}

func (p *plistParser) expect(c byte) error {
	p.skipSpace()
	if p.pos >= len(p.src) || p.src[p.pos] != c {
		return fmt.Errorf("plist: expected %q at offset %d", c, p.pos)
	}
	p.pos++
	return nil
}
