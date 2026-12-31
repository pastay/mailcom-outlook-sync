package graph

import (
	"regexp"
	"strings"
)

var (
	reAngleAddress = regexp.MustCompile(`^(?:"?([^"]*)"?\s*)?<([^<>\s@]+@[^<>\s@]+)>$`)
	rePlainAddress = regexp.MustCompile(`([^\s<>]+@[^\s<>]+)`)
)

type EmailAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type Recipient struct {
	EmailAddress EmailAddress `json:"emailAddress"`
}

func ParseAddressEntry(raw string) *Recipient {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	if m := reAngleAddress.FindStringSubmatch(text); len(m) == 3 {
		name := strings.TrimSpace(m[1])
		address := strings.TrimSpace(m[2])
		return &Recipient{
			EmailAddress: EmailAddress{
				Name:    name,
				Address: address,
			},
		}
	}
	if m := rePlainAddress.FindStringSubmatch(text); len(m) == 2 {
		return &Recipient{
			EmailAddress: EmailAddress{
				Address: strings.TrimSpace(m[1]),
			},
		}
	}
	return nil
}

// ParseAddressList 解析地址列表并始终返回非 nil 切片，确保 JSON 序列化为 [] 而非 null。
func ParseAddressList(values []string) []Recipient {
	out := make([]Recipient, 0, len(values))
	for _, raw := range values {
		if entry := ParseAddressEntry(raw); entry != nil {
			out = append(out, *entry)
		}
	}
	return out
}
