package main

import "strings"

const (
	thinkOpen               = "<think>"
	thinkClose              = "</think>"
	unmatchedThinkCloseText = "upstream emitted an unmatched thinking close tag"
)

type thoughtPiece struct {
	Text      string
	Reasoning string
	Err       string
}

type thoughtSplitter struct {
	pending string
	inThink bool
}

func (s *thoughtSplitter) feed(input string) []thoughtPiece {
	s.pending += input
	var out []thoughtPiece
	for s.pending != "" {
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
			continue
		}

		open := strings.Index(s.pending, thinkOpen)
		close := strings.Index(s.pending, thinkClose)
		at := -1
		if open >= 0 && (close < 0 || open < close) {
			at = open
		} else if close >= 0 {
			return append(out, thoughtPiece{Err: unmatchedThinkCloseText})
		}
		if at < 0 {
			keep := partialTagSuffix(s.pending, thinkOpen, thinkClose)
			if keep < len(s.pending) {
				out = append(out, thoughtPiece{Text: s.pending[:len(s.pending)-keep]})
			}
			s.pending = s.pending[len(s.pending)-keep:]
			return out
		}
		if at > 0 {
			out = append(out, thoughtPiece{Text: s.pending[:at]})
		}
		s.pending = s.pending[at+len(thinkOpen):]
		s.inThink = true
	}
	return out
}

func (s *thoughtSplitter) flush() []thoughtPiece {
	if s.pending == "" {
		s.inThink = false
		return nil
	}
	piece := thoughtPiece{Text: s.pending}
	if s.inThink {
		piece = thoughtPiece{Reasoning: s.pending}
	}
	s.pending = ""
	s.inThink = false
	return []thoughtPiece{piece}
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
