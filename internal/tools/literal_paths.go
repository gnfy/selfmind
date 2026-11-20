package tools

import (
	"fmt"
	"path/filepath"
	"strings"
)

// File tool paths are literal. Reserve only the runtime-owned shell placeholder;
// ordinary dollar signs remain valid filenames and are never expanded server-side.
func validateLiteralRuntimePaths(name string, args map[string]interface{}) error {
	switch name {
	case "write_file", "read_file", "patch", "batch_read", "edit_file", "ls_r", "search_files":
	default:
		return nil
	}
	check := func(path string) error {
		for _, part := range strings.Split(filepath.ToSlash(path), "/") {
			if part == "$SELFMIND_RUN_TMP" || part == "${SELFMIND_RUN_TMP}" {
				return fmt.Errorf("file paths are literal; $SELFMIND_RUN_TMP is a shell-only variable. Use a workspace-relative file path, or a shell tool with this variable")
			}
		}
		return nil
	}
	var walk func(interface{}) error
	walk = func(v interface{}) error {
		switch x := v.(type) {
		case map[string]interface{}:
			for k, v := range x {
				if k == "path" || k == "paths" {
					switch p := v.(type) {
					case string:
						if err := check(p); err != nil {
							return err
						}
					case []interface{}:
						for _, item := range p {
							if path, ok := item.(string); ok {
								if err := check(path); err != nil {
									return err
								}
							}
						}
					}
				}
				switch v.(type) {
				case map[string]interface{}, []interface{}:
					if err := walk(v); err != nil {
						return err
					}
				}
			}
		case []interface{}:
			for _, v := range x {
				if err := walk(v); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(args); err != nil {
		return err
	}
	if name == "patch" {
		if patch, ok := args["patch"].(string); ok {
			// Validate actual operation paths, not the bounded display summary.
			ops, err := parseV4APatch(patch)
			if err != nil {
				return err
			}
			for _, op := range ops {
				if err := check(op.FilePath); err != nil {
					return err
				}
				if err := check(op.NewPath); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
