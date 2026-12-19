package upstream

import (
	"maps"
	"slices"
	"strings"
)

// Metadata is scoped to one choice and one tool. The first nonempty ID is
// immutable, including when the provider fills it in after the first delta.
type toolPosition struct{ choice, index int }
type choiceToolID struct {
	choice int
	id     string
}
type toolCursor struct {
	id         string
	name, args strings.Builder
	repeats    int
}

// An identical name carried with multiple argument chunks is usually repeated
// metadata. A declared prefix (go + go -> gogo_tool) disambiguates it.
// Index the request lazily: most responses never need the tool catalogue.
func (s *chatSemantic) duplicateName(c *toolCursor, name, id, args string) bool {
	if c.name.String() != name {
		return false
	}
	if s.declared == nil && len(s.tools) > 0 {
		s.declared = make([]string, 0, len(s.tools))
		for _, raw := range s.tools {
			tool, _ := raw.(map[string]any)
			fn, _ := tool["function"].(map[string]any)
			if n, _ := fn["name"].(string); n != "" {
				s.declared = append(s.declared, n)
			}
		}
		slices.Sort(s.declared)
	}
	if len(s.declared) > 0 {
		if _, exact := slices.BinarySearch(s.declared, name); exact {
			return true
		}
		doubled := name + name
		if i, _ := slices.BinarySearch(s.declared, doubled); i < len(s.declared) && strings.HasPrefix(s.declared[i], doubled) {
			return false
		}
	}
	// A standalone name suffix after argument data can also be a correction
	// derived from a complete message snapshot by a previous relay.
	return args != "" || id != "" || c.args.Len() == 0
}

// Deltas and snapshots share the same cursor. Copy only maps whose metadata
// changes so forwarding a normalized event never mutates the source frame.
func (s *chatSemantic) normalizeTool(choice int, call map[string]any, snapshot bool) (map[string]any, error) {
	pos := toolPosition{choice, chatIndex(call["index"])}
	if s.toolCursors == nil {
		s.toolCursors = make(map[toolPosition]*toolCursor)
	}
	c := s.toolCursors[pos]
	if c == nil {
		if err := s.reserveIndex(); err != nil {
			return nil, err
		}
		c = &toolCursor{}
		s.toolCursors[pos] = c
	}
	id, _ := call["id"].(string)
	if id != "" {
		if c.id != "" {
			if c.id != id {
				return nil, errConflictingToolSnapshot
			}
			call = maps.Clone(call)
			delete(call, "id")
		} else {
			if err := s.reserveMetadata(len(id)); err != nil {
				return nil, err
			}
			key := choiceToolID{choice, id}
			if _, used := s.toolIDs[key]; used {
				return nil, errConflictingToolSnapshot
			}
			if s.toolIDs == nil {
				s.toolIDs = make(map[choiceToolID]struct{})
			}
			s.toolIDs[key] = struct{}{}
			c.id = id
		}
	}
	fn, _ := call["function"].(map[string]any)
	name, _ := fn["name"].(string)
	args, hasArgs := fn["arguments"].(string)
	if snapshot && hasArgs {
		if !strings.HasPrefix(args, c.args.String()) {
			return nil, errConflictingToolSnapshot
		}
		args = args[c.args.Len():]
	}
	part, err := s.namePart(c, name, id, args, snapshot)
	if err != nil {
		return nil, err
	}
	if snapshot && hasArgs || part != name {
		call = maps.Clone(call)
		fn = maps.Clone(fn)
		if snapshot && hasArgs {
			fn["arguments"] = args
		}
		if part == "" {
			delete(fn, "name")
		} else {
			fn["name"] = part
		}
		call["function"] = fn
	}
	c.args.WriteString(args)
	c.name.WriteString(part)
	return call, nil
}

func (s *chatSemantic) namePart(c *toolCursor, name, id, args string, snapshot bool) (string, error) {
	if name == "" {
		return "", nil
	}
	if snapshot && c.name.Len() > 0 {
		previous := c.name.String()
		if name == previous {
			return "", nil
		}
		// Recover a real repeated fragment only when a full snapshot confirms
		// exactly the repetitions previously suppressed. Other changes conflict.
		count := len(name) / len(previous)
		if count < 2 || count-1 > c.repeats || len(name)%len(previous) != 0 || strings.Repeat(previous, count) != name {
			return "", errConflictingToolSnapshot
		}
		c.repeats = 0
		return name[len(previous):], nil
	}
	// Charge even suppressed metadata to preserve the stream size bound.
	if err := s.reserveMetadata(len(name)); err != nil {
		return "", err
	}
	if s.duplicateName(c, name, id, args) {
		c.repeats++
		return "", nil
	}
	c.repeats = 0
	return name, nil
}
