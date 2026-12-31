package mailcom

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	mailIDPathRe         = regexp.MustCompile(`(?:^|/)Mail/([^/?#]+)`)
	mailIDPrefixRe       = regexp.MustCompile(`^(?:\.\./|/)*Mail/`)
	attachmentIDPathRe   = regexp.MustCompile(`(?:^|/)Attachment/([^/?#]+)`)
	attachmentIDPrefixRe = regexp.MustCompile(`^(?:\.\./|/)*Attachment/`)
	folderIDPathRe       = regexp.MustCompile(`(?:^|/)Folder/([^/?#]+)`)
	folderIDPrefixRe     = regexp.MustCompile(`^(?:\.\./|/)*Folder/`)
)

func normalizeID(input, label string, pathRe, prefixRe *regexp.Regexp) (string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", &ValidationError{Message: fmt.Sprintf("expected a non-empty %s", label)}
	}
	decoded, err := url.PathUnescape(trimmed)
	if err != nil {
		decoded = trimmed
	}
	if m := pathRe.FindStringSubmatch(decoded); len(m) == 2 && m[1] != "" {
		return m[1], nil
	}
	cleaned := strings.TrimLeft(prefixRe.ReplaceAllString(decoded, ""), "/")
	if cleaned == "" {
		return "", &ValidationError{Message: fmt.Sprintf("could not parse %s from %q", label, input)}
	}
	return cleaned, nil
}

func NormalizeMailID(input string) (string, error) {
	return normalizeID(input, "mail ID", mailIDPathRe, mailIDPrefixRe)
}

func NormalizeAttachmentID(input string) (string, error) {
	return normalizeID(input, "attachment ID", attachmentIDPathRe, attachmentIDPrefixRe)
}

func NormalizeFolderID(input string) (string, error) {
	return normalizeID(input, "folder ID", folderIDPathRe, folderIDPrefixRe)
}

func MailURI(mailID string) (string, error) {
	id, err := NormalizeMailID(mailID)
	if err != nil {
		return "", err
	}
	return "../../Mail/" + id, nil
}

func FolderURI(folderID string) (string, error) {
	id, err := NormalizeFolderID(folderID)
	if err != nil {
		return "", err
	}
	return "/Folder/" + id, nil
}
