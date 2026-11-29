package index

import (
	"strconv"
	"strings"
)

type parsedSemver struct {
	major int
	minor int
	patch int
	pre   []string
	valid bool
}

func parseSemver(v string) parsedSemver {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	var pre []string
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		preStr := v[idx+1:]
		v = v[:idx]
		if preStr == "" {
			return parsedSemver{}
		}
		pre = strings.Split(preStr, ".")
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return parsedSemver{}
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return parsedSemver{}
	}
	return parsedSemver{major: maj, minor: min, patch: pat, pre: pre, valid: true}
}

// CompareSemver compares two SemVer 2.0 strings (-1 if a < b, 0 if equal, +1 if a > b).
// Invalid strings sort before valid SemVer strings, falling back to lexical order.
func CompareSemver(a, b string) int {
	pa := parseSemver(a)
	pb := parseSemver(b)
	if !pa.valid || !pb.valid {
		if pa.valid != pb.valid {
			if pa.valid {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	}
	if pa.major != pb.major {
		return cmpInt(pa.major, pb.major)
	}
	if pa.minor != pb.minor {
		return cmpInt(pa.minor, pb.minor)
	}
	if pa.patch != pb.patch {
		return cmpInt(pa.patch, pb.patch)
	}
	// Release > prerelease.
	if len(pa.pre) == 0 && len(pb.pre) == 0 {
		return 0
	}
	if len(pa.pre) == 0 {
		return 1
	}
	if len(pb.pre) == 0 {
		return -1
	}
	for i := 0; i < len(pa.pre) && i < len(pb.pre); i++ {
		if pa.pre[i] == pb.pre[i] {
			continue
		}
		ai, aNum := parsePositiveInt(pa.pre[i])
		bi, bNum := parsePositiveInt(pb.pre[i])
		switch {
		case aNum && bNum:
			return cmpInt(ai, bi)
		case aNum && !bNum:
			return -1
		case !aNum && bNum:
			return 1
		default:
			return strings.Compare(pa.pre[i], pb.pre[i])
		}
	}
	return cmpInt(len(pa.pre), len(pb.pre))
}

func parsePositiveInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
