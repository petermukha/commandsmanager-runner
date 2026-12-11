package runner

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type importEntry struct {
	ActionRef
	Script, Shell, Directory string
	Timeout                  int
}

var plainScalar = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// parseImport accepts a restricted YAML sequence of flat mappings. This
// format has no tags, anchors, aliases, directives, or implicit types.
func parseImport(path string) (map[string]importEntry, error) {
	raw, err := readScript(path)
	if err != nil {
		return nil, err
	}
	invalid := errors.New("invalid YAML approval plan; use the documented flat format")
	var rows []map[string]string
	root := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if !root {
			root = line == "actions:"
			if !root {
				return nil, invalid
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "  - "):
			rows = append(rows, make(map[string]string))
			if len(rows) > 16 {
				return nil, invalid
			}
			line = line[4:]
		case strings.HasPrefix(line, "    ") && len(rows) > 0:
			line = line[4:]
		default:
			return nil, invalid
		}
		key, value, ok := strings.Cut(line, ": ")
		row := rows[len(rows)-1]
		if !ok || row[key] != "" {
			return nil, invalid
		}
		switch key {
		case "action", "revision", "script", "shell", "directory", "timeout":
		default:
			return nil, invalid
		}
		if strings.HasPrefix(value, "\"") {
			if key == "timeout" || json.Unmarshal([]byte(value), &value) != nil || value == "" || strings.ContainsAny(value, "\r\n\x00") {
				return nil, invalid
			}
		} else if !plainScalar.MatchString(value) {
			return nil, invalid
		}
		row[key] = value
	}
	if len(rows) == 0 {
		return nil, invalid
	}
	items := make(map[string]importEntry, len(rows))
	for _, row := range rows {
		seconds, err := strconv.Atoi(row["timeout"])
		id, revision := row["action"], row["revision"]
		if len(row) != 6 || !idPattern.MatchString(id) || !revisionPattern.MatchString(revision) ||
			!filepath.IsAbs(row["script"]) || !filepath.IsAbs(row["directory"]) ||
			err != nil || seconds < 1 || seconds > 3600 || items[id].ActionID != "" {
			return nil, invalid
		}
		items[id] = importEntry{ActionRef{id, revision}, row["script"], row["shell"], row["directory"], seconds}
	}
	return items, nil
}
