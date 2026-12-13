package main

import (
	"errors"
	"fmt"

	"net/url"

	"regexp"
	"strings"
)

var (
	digitsRe = regexp.MustCompile(`^\d+$`)
	pathIDRe = regexp.MustCompile(`/(\d+)(?:$|[/?#])`)
)

func parseAdamID(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", errors.New("amcore: empty track URL or adamId")
	}
	if digitsRe.MatchString(s) {
		return s, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("amcore: parse link %q: %w", input, err)
	}
	if iParam := strings.TrimSpace(u.Query().Get("i")); digitsRe.MatchString(iParam) {
		return iParam, nil
	}
	matches := pathIDRe.FindAllStringSubmatch(u.Path, -1)
	if len(matches) > 0 {
		return matches[len(matches)-1][1], nil
	}
	return "", fmt.Errorf("amcore: cannot extract numeric adamId from %q", input)
}
