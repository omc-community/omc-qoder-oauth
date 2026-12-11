package main

import "strings"

const (
	thinkOpen                = "<think>"
	thinkClose               = "</think>"
	unmatchedThinkCloseText  = "upstream emitted an unmatched thinking close tag"
	unmatchedThinkCloseLimit = 10
	initialContentLimit      = 128
)

type thoughtPiece struct {
	Text      string
	Reasoning string
	Err       string
}

type thoughtSplitter struct {
	pending   string
	inThink   bool
	decided   bool
	unmatched int
}

func (s *thoughtSplitter) feed(input string) []thoughtPiece {
	s.pending += input
	var out []thoughtPiece
	for {
		if s.inThink {
			end := strings.Index(s.pending, thinkClose)
			if end < 0 {
				keep := partialTagSuffix(s.pending, thinkClose)
				if keep < len(s.pending) {
					out = append(out, thoughtPiece{Reasoning: s.pending[:len(s.pending)-keep]})
				}
				s.pending = s.pending[len(s.pending)-keep:]
				return out
			}
			if end > 0 {
				out = append(out, thoughtPiece{Reasoning: s.pending[:end]})
			}
			s.pending = s.pending[end+len(thinkClose):]
			s.inThink = false
			s.decided = true
			continue
		}
		if !s.decided {
			trimmed := strings.TrimLeft(s.pending, " \t\r\n")
			if trimmed == "" {
				out = append(out, thoughtPiece{Text: s.pending})
				s.pending = ""
				return out
			}
			if strings.HasPrefix(trimmed, thinkOpen) {
				leading := s.pending[:len(s.pending)-len(trimmed)]
				if leading != "" {
					out = append(out, thoughtPiece{Text: leading})
				}
				s.pending = trimmed[len(thinkOpen):]
				s.inThink = true
				continue
			}
			if strings.HasPrefix(trimmed, thinkClose) {
				return append(out, thoughtPiece{Err: unmatchedThinkCloseText})
			}
			if isTagPrefix(trimmed, thinkOpen, thinkClose) {
				return out
			}
			if strings.HasPrefix(trimmed, "<") {
				s.decided = true
				continue
			}
			if strings.Contains(trimmed, "<tool_call") || strings.Contains(trimmed, "<invoke") || strings.Contains(trimmed, "<function_calls") || strings.Contains(trimmed, "<function=") {
				s.decided = true
				continue
			}
			if end := strings.Index(trimmed, thinkClose); end >= 0 {
				if looksCodeLike(trimmed[:end]) {
					s.decided = true
					continue
				}
				if end <= initialContentLimit {
					return append(out, thoughtPiece{Err: unmatchedThinkCloseText})
				}
			}
			if len(s.pending) < initialContentLimit {
				return out
			}
			s.decided = true
			continue
		}

		combined := s.pending
		keep := partialTagSuffix(combined, thinkClose)
		scan := combined
		if keep > 0 {
			scan = combined[:len(combined)-keep]
		}
		if count := strings.Count(scan, thinkClose); count > 0 {
			s.unmatched += count
			if s.unmatched >= unmatchedThinkCloseLimit {
				return append(out, thoughtPiece{Err: unmatchedThinkCloseText})
			}
		}
		if keep < len(combined) {
			out = append(out, thoughtPiece{Text: combined[:len(combined)-keep]})
		}
		s.pending = combined[len(combined)-keep:]
		return out
	}
}

func (s *thoughtSplitter) flush() []thoughtPiece {
	if s.pending == "" {
		s.inThink = false
		s.decided = true
		return nil
	}
	piece := thoughtPiece{Text: s.pending}
	if s.inThink {
		piece = thoughtPiece{Reasoning: s.pending}
	}
	s.pending = ""
	s.inThink = false
	s.decided = true
	return []thoughtPiece{piece}
}

func isTagPrefix(text string, tags ...string) bool {
	for _, tag := range tags {
		if len(text) < len(tag) && strings.HasPrefix(tag, text) {
			return true
		}
	}
	return false
}

func looksCodeLike(text string) bool {
	return strings.ContainsAny(text, "=\"`{}[]")
}

func partialTagSuffix(text string, tags ...string) int {
	keep := 0
	for _, tag := range tags {
		limit := len(tag) - 1
		if len(text) < limit {
			limit = len(text)
		}
		for size := limit; size > keep; size-- {
			if strings.HasSuffix(text, tag[:size]) {
				keep = size
				break
			}
		}
	}
	return keep
}
