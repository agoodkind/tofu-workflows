package terrakubequeue

import (
	"path"
	"slices"
	"strings"
)

const (
	globDoubleStar = "**"
	globMetaChars  = "*?"
	parentSegment  = ".."
)

func isGlobInput(input string) bool {
	return strings.ContainsAny(input, globMetaChars)
}

func validGlobPattern(pattern string) bool {
	if pattern == "" || strings.HasPrefix(pattern, repoPathSeparator) {
		return false
	}

	for segment := range strings.SplitSeq(pattern, repoPathSeparator) {
		if segment == parentSegment {
			return false
		}

		if segment == globDoubleStar {
			continue
		}

		if _, err := path.Match(segment, ""); err != nil {
			return false
		}
	}

	return true
}

func matchGlob(pattern, file string) bool {
	if pattern == "" || file == "" {
		return false
	}

	patternSegments := compactDoubleStars(strings.Split(pattern, repoPathSeparator))
	fileSegments := strings.Split(file, repoPathSeparator)

	return matchGlobSegments(patternSegments, fileSegments)
}

func compactDoubleStars(segments []string) []string {
	compacted := make([]string, 0, len(segments))
	for _, segment := range segments {
		if segment == globDoubleStar && len(compacted) > 0 &&
			compacted[len(compacted)-1] == globDoubleStar {
			continue
		}

		compacted = append(compacted, segment)
	}

	return compacted
}

func matchGlobSegments(pattern, name []string) bool {
	matched := make([]bool, len(name)+1)
	matched[0] = true

	for segIdx, segment := range pattern {
		if segment == globDoubleStar {
			matched = advanceDoubleStar(matched, len(name), segIdx == len(pattern)-1)

			continue
		}

		next, ok := advanceGlobSegment(matched, segment, name)
		if !ok {
			return false
		}

		matched = next
	}

	return matched[len(name)]
}

func advanceDoubleStar(matched []bool, nameLen int, trailing bool) []bool {
	if trailing {
		next := make([]bool, nameLen+1)
		for idx := 1; idx <= nameLen; idx++ {
			next[idx] = matched[idx-1] || next[idx-1]
		}

		return next
	}

	next := slices.Clone(matched)

	for idx := 1; idx <= nameLen; idx++ {
		if next[idx-1] {
			next[idx] = true
		}
	}

	return next
}

func advanceGlobSegment(matched []bool, segment string, name []string) ([]bool, bool) {
	next := make([]bool, len(name)+1)
	for idx := 1; idx <= len(name); idx++ {
		if !matched[idx-1] {
			continue
		}

		ok, err := path.Match(segment, name[idx-1])
		if err != nil {
			return nil, false
		}

		next[idx] = ok
	}

	return next, true
}
