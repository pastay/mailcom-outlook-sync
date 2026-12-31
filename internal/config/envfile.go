package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type EnvPair struct {
	Key   string
	Value string
}

// LoadOptionalEnvFile 尝试加载 <dataDir>/.env，不覆盖当前进程已存在的环境变量。
// 文件不存在时返回 (false, nil)。
func LoadOptionalEnvFile(dataDir string) (bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultDataDir
	}
	return LoadEnvFileWith(filepath.Join(dataDir, ".env"), os.LookupEnv, os.Setenv)
}

// LoadEnvFileWith 可注入环境变量读写函数，便于单元测试。
func LoadEnvFileWith(
	path string,
	lookup func(string) (string, bool),
	set func(string, string) error,
) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}

	// 先完成文件内去重（last-wins），再统一与进程环境对比，防止同一文件里后行被前行的 set 挡住。
	for _, pair := range ParseEnv(string(raw)) {
		if _, exists := lookup(pair.Key); exists {
			continue
		}
		if err := set(pair.Key, pair.Value); err != nil {
			return true, err
		}
	}
	return true, nil
}

// ParseEnv 解析 .env 文本（不做 $VAR 变量插值，对齐 Node.js 22 process.loadEnvFile）。
func ParseEnv(content string) []EnvPair {
	s := strings.TrimPrefix(content, "\uFEFF")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	var order []string
	values := make(map[string]string)

	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '#' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}

		// 支持可选的 `export ` 前缀，避免误切 `export=1`。
		if strings.HasPrefix(s[i:], "export") && i+6 < len(s) && (s[i+6] == ' ' || s[i+6] == '\t') {
			i += 6
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
		}

		keyStart := i
		for i < len(s) && s[i] != '=' && s[i] != '\n' {
			i++
		}
		if i >= len(s) || s[i] == '\n' {
			continue
		}

		key := strings.TrimSpace(s[keyStart:i])
		i++ // skip '='
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}

		if !isValidEnvKey(key) {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}

		var val string
		if i < len(s) && s[i] == '"' {
			i++
			var b strings.Builder
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					switch s[i+1] {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case '"':
						b.WriteByte('"')
					case '\\':
						b.WriteByte('\\')
					default:
						b.WriteByte('\\')
						b.WriteByte(s[i+1])
					}
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			val = b.String()
			for i < len(s) && s[i] != '\n' {
				i++
			}
		} else if i < len(s) && (s[i] == '\'' || s[i] == '`') {
			quote := s[i]
			i++
			valStart := i
			for i < len(s) && s[i] != quote {
				i++
			}
			val = s[valStart:i]
			if i < len(s) && s[i] == quote {
				i++
			}
			for i < len(s) && s[i] != '\n' {
				i++
			}
		} else {
			valStart := i
			for i < len(s) && s[i] != '\n' {
				i++
			}
			line := s[valStart:i]
			// 仅当 `#` 位于行值开头或前导为空白时视为行内注释，保留 URL fragment（如 https://host/#anchor）。
			for j := 0; j < len(line); j++ {
				if line[j] == '#' && (j == 0 || line[j-1] == ' ' || line[j-1] == '\t') {
					line = line[:j]
					break
				}
			}
			val = strings.TrimRight(line, " \t")
		}

		if _, seen := values[key]; !seen {
			order = append(order, key)
		}
		values[key] = val
	}

	out := make([]EnvPair, 0, len(order))
	for _, k := range order {
		out = append(out, EnvPair{Key: k, Value: values[k]})
	}
	return out
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}
