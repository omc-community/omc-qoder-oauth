package main

import "strings"

const (
	thinkOpen               = "<think>"
	thinkClose              = "</think>"
	unmatchedThinkCloseText = "upstream emitted an unmatched thinking close tag"

	// maxLeadingWhitespace bounds buffered leading whitespace before the first
	// non-whitespace token arrives.
	maxLeadingWhitespace = 4096

	// bootstrapProbeLimit is the maximum prefix (from the first non-whitespace
	// byte) inspected before committing to streaming mode. Every observed
	// upstream noise collapse emits >=2 non-code unmatched </think> tags well
	// within this window (at bytes 34, 34, 117, and 105). Once committed to
	// streaming mode, thoughtSplitter never emits an error mid-stream.
	bootstrapProbeLimit = 192
)

var toolOpenerMarks = []string{
	"<tool_call",
	"<invoke",
	"<function_calls",
	"<antml:invoke",
	"<antml:function_calls",
	"<function=",
}

type thoughtPiece struct {
	Text      string
	Reasoning string
	Err       string
}

type thoughtPhase uint8

const (
	phaseLeading thoughtPhase = iota
	phaseProbe
	phaseStream
)

type probeOutcome uint8

const (
	probeNeedMore probeOutcome = iota
	probeCommit
	probeReject
)

// thoughtSplitter separates <think>...</think> reasoning blocks from assistant
// text while respecting Markdown code environments (fenced code blocks, inline
// code spans, 4-space/tab indented lines, and quoted string literals).
//
// Invariants:
//   - Once any effective output has been committed (or markCommitted is called
//     due to native reasoning_content / tool_calls), thoughtSplitter NEVER
//     emits Err. Mid-stream 502 aborts are structurally impossible.
//   - Leading whitespace is buffered until the first non-whitespace token is
//     classified, preventing orphan "\n" chunks ahead of <think> and keeping
//     leading </think> errors inside the retryable bootstrap window.
//   - Single-chunk and arbitrary chunked feeds produce identical outcomes,
//     including when tags or delimiters cross chunk or window boundaries.
type thoughtSplitter struct {
	phase      thoughtPhase
	buf        string
	probeStart int

	inThink    bool
	thinkDepth int
	streamCtx  mdState
	thinkCtx   mdState

	committed bool
	failed    bool
}

func (s *thoughtSplitter) ensureStreamCtx() {
	if !s.streamCtx.initialized {
		s.streamCtx = newMDState(true, true)
	}
}

// markCommitted notifies the splitter that output has already been emitted on
// another channel (such as native reasoning_content). Any text currently held
// in the bootstrap probe window is flushed in order and subsequent inputs can
// never emit a 502 error.
func (s *thoughtSplitter) markCommitted() []thoughtPiece {
	s.committed = true
	if s.failed {
		return nil
	}
	if s.phase == phaseProbe {
		return s.commitProbe(false)
	}
	return nil
}

func (s *thoughtSplitter) feed(input string) []thoughtPiece {
	if input == "" || s.failed {
		return nil
	}
	if s.phase == phaseStream && s.buf == "" {
		if piece, ok := s.fastPass(input); ok {
			s.committed = true
			return []thoughtPiece{piece}
		}
	}
	s.buf += input
	return s.step(false)
}

func (s *thoughtSplitter) flush() []thoughtPiece {
	if s.failed {
		s.buf = ""
		return nil
	}
	var out []thoughtPiece
	switch s.phase {
	case phaseLeading, phaseProbe:
		if s.buf != "" {
			out = s.step(true)
			if s.failed {
				return out
			}
		}
		s.phase = phaseStream
		s.ensureStreamCtx()
		s.inThink = false
		s.thinkDepth = 0
		s.buf = ""
		s.committed = true
		return out
	default:
		out = s.processStream(true)
		s.inThink = false
		s.thinkDepth = 0
		s.buf = ""
		s.committed = true
		return out
	}
}

func (s *thoughtSplitter) step(eof bool) []thoughtPiece {
	var out []thoughtPiece
	for {
		switch s.phase {
		case phaseLeading:
			done, pieces := s.stepLeading(eof)
			out = append(out, pieces...)
			if done || s.failed {
				return out
			}
		case phaseProbe:
			done, pieces := s.stepProbe(eof)
			out = append(out, pieces...)
			if done || s.failed {
				return out
			}
		case phaseStream:
			out = append(out, s.processStream(eof)...)
			return out
		}
	}
}

func (s *thoughtSplitter) stepLeading(eof bool) (bool, []thoughtPiece) {
	first := -1
	col := 0
	for i := 0; i < len(s.buf); i++ {
		switch s.buf[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - (col % 4)
		case '\r':
		case '\n':
			col = 0
		default:
			first = i
		}
		if first >= 0 {
			break
		}
	}
	if first < 0 {
		if len(s.buf) >= maxLeadingWhitespace || eof {
			s.phase = phaseStream
			s.ensureStreamCtx()
			return false, nil
		}
		return true, nil
	}

	// Four or more leading columns (spaces or a tab) start a Markdown indented
	// code block; preserve all whitespace and stream verbatim without splitting.
	if col >= 4 {
		s.phase = phaseStream
		s.ensureStreamCtx()
		return false, nil
	}

	rest := s.buf[first:]
	if strings.HasPrefix(rest, thinkOpen) {
		// Drop pure leading whitespace before a leading <think> block so
		// Reasoning precedes Text without an orphan whitespace chunk.
		s.buf = rest[len(thinkOpen):]
		s.phase = phaseStream
		s.ensureStreamCtx()
		s.inThink = true
		s.thinkDepth = 1
		s.thinkCtx = newMDState(false, false)
		return false, nil
	}
	if strings.HasPrefix(rest, thinkClose) {
		if !s.committed {
			s.failed = true
			s.buf = ""
			return true, []thoughtPiece{{Err: unmatchedThinkCloseText}}
		}
		s.phase = phaseStream
		s.ensureStreamCtx()
		return false, nil
	}
	if !eof && isTagPrefix(rest, thinkOpen, thinkClose) {
		return true, nil
	}

	if s.committed {
		s.phase = phaseStream
		s.ensureStreamCtx()
		return false, nil
	}

	s.probeStart = first
	s.phase = phaseProbe
	return false, nil
}

func (s *thoughtSplitter) stepProbe(eof bool) (bool, []thoughtPiece) {
	if s.committed {
		return true, s.commitProbe(eof)
	}
	switch probeScan(s.buf, s.probeStart, eof) {
	case probeNeedMore:
		return true, nil
	case probeReject:
		s.failed = true
		s.buf = ""
		return true, []thoughtPiece{{Err: unmatchedThinkCloseText}}
	default:
		return true, s.commitProbe(eof)
	}
}

func (s *thoughtSplitter) commitProbe(eof bool) []thoughtPiece {
	s.phase = phaseStream
	s.ensureStreamCtx()
	return s.processStream(eof)
}

// probeScan inspects at most bootstrapProbeLimit bytes starting at probeStart
// (plus completing any <think>/</think> tag that starts before that boundary)
// to decide whether the response is an upstream noise collapse, safe to commit
// to streaming mode, or still needs more bytes.
func probeScan(buf string, probeStart int, eof bool) probeOutcome {
	st := newMDState(true, true)
	windowEnd := probeStart + bootstrapProbeLimit
	unmatchedClose := 0
	pendingQuotedClose := 0
	quoteSawThinkTag := false

	i := 0
	for i < len(buf) && i < windowEnd {
		b := buf[i]

		// Finalize an active backtick/tilde run before inspecting a different byte.
		if st.runChar != 0 && b != st.runChar {
			st.finishRun()
			if unmatchedClose == 0 && (st.fenceChar != 0 || st.closedInlineCode) {
				return probeCommit
			}
		}

		if b == '<' {
			if st.inCodeBeforeNonSpace() {
				st.stepByte(b)
				if unmatchedClose == 0 && st.indentedLine {
					return probeCommit
				}
				i++
				continue
			}

			if st.quoteChar != 0 {
				if strings.HasPrefix(buf[i:], thinkClose) {
					pendingQuotedClose++
					quoteSawThinkTag = true
					st.skipTag(thinkClose)
					i += len(thinkClose)
					continue
				}
				if strings.HasPrefix(buf[i:], thinkOpen) {
					quoteSawThinkTag = true
					st.skipTag(thinkOpen)
					i += len(thinkOpen)
					continue
				}
				if !eof && isTagPrefix(buf[i:], thinkOpen, thinkClose) {
					return probeNeedMore
				}
				st.stepByte(b)
				i++
				continue
			}

			// Outside code and outside quotes.
			if strings.HasPrefix(buf[i:], thinkOpen) {
				return probeCommit
			}
			if strings.HasPrefix(buf[i:], thinkClose) {
				unmatchedClose++
				if unmatchedClose >= 2 {
					return probeReject
				}
				st.skipTag(thinkClose)
				i += len(thinkClose)
				continue
			}
			if unmatchedClose == 0 && hasAnyPrefix(buf[i:], toolOpenerMarks) {
				return probeCommit
			}
			if !eof && isTagPrefix(buf[i:], thinkOpen, thinkClose) {
				return probeNeedMore
			}
		}

		wasQuote := st.quoteChar != 0
		st.stepByte(b)
		if wasQuote && st.quoteChar == 0 {
			if st.closedQuote {
				// Properly closed single-line string literal: any </think> inside
				// it was a quoted literal, not an unmatched collapse tag.
				pendingQuotedClose = 0
				if quoteSawThinkTag && unmatchedClose == 0 {
					return probeCommit
				}
				quoteSawThinkTag = false
			} else {
				// Line ended without closing the quote; any </think> after it was
				// unquoted prose/noise.
				unmatchedClose += pendingQuotedClose
				pendingQuotedClose = 0
				quoteSawThinkTag = false
				if unmatchedClose >= 2 {
					return probeReject
				}
			}
		}
		if unmatchedClose == 0 && (st.fenceChar != 0 || st.closedInlineCode || st.indentedLine) {
			return probeCommit
		}
		i++
	}

	if i >= windowEnd {
		return probeCommit
	}
	if !eof {
		return probeNeedMore
	}
	st.finishRun()
	if st.quoteChar != 0 {
		unmatchedClose += pendingQuotedClose
	}
	if unmatchedClose >= 2 {
		return probeReject
	}
	return probeCommit
}

func (s *thoughtSplitter) fastPass(input string) (thoughtPiece, bool) {
	s.ensureStreamCtx()
	if !s.inThink {
		m := &s.streamCtx
		if m.runChar != 0 || m.quoteChar != 0 {
			return thoughtPiece{}, false
		}
		if m.fenceChar != 0 {
			if !m.atLineStart && !m.closingFence && !hasAnyByte(input, '\n', '\r') {
				m.recordTail(input)
				return thoughtPiece{Text: input}, true
			}
			return thoughtPiece{}, false
		}
		if m.indentedLine {
			if !hasAnyByte(input, '\n', '\r') {
				m.recordTail(input)
				return thoughtPiece{Text: input}, true
			}
			return thoughtPiece{}, false
		}
		if m.atLineStart || m.fenceInfo > 0 || m.inlineLen > 0 {
			return thoughtPiece{}, false
		}
		for i := 0; i < len(input); i++ {
			switch input[i] {
			case '<', '`', '\'', '"', '\n', '\r':
				return thoughtPiece{}, false
			}
		}
		m.recordTail(input)
		return thoughtPiece{Text: input}, true
	}

	m := &s.thinkCtx
	if m.runChar != 0 {
		return thoughtPiece{}, false
	}
	if m.fenceChar != 0 {
		if !m.atLineStart && !m.closingFence && !hasAnyByte(input, '\n', '\r') {
			m.recordTail(input)
			return thoughtPiece{Reasoning: input}, true
		}
		return thoughtPiece{}, false
	}
	if m.atLineStart || m.fenceInfo > 0 || m.inlineLen > 0 {
		return thoughtPiece{}, false
	}
	for i := 0; i < len(input); i++ {
		switch input[i] {
		case '<', '`', '\n', '\r':
			return thoughtPiece{}, false
		}
	}
	m.recordTail(input)
	return thoughtPiece{Reasoning: input}, true
}

func (s *thoughtSplitter) processStream(eof bool) []thoughtPiece {
	s.ensureStreamCtx()
	var out []thoughtPiece
	for s.buf != "" {
		if !s.inThink {
			emitStart := 0
			i := 0
			switched := false
			held := false
			for i < len(s.buf) {
				b := s.buf[i]
				if b == '<' {
					s.streamCtx.finishRun()
					if !s.streamCtx.inCodeBeforeNonSpace() && s.streamCtx.quoteChar == 0 {
						if strings.HasPrefix(s.buf[i:], thinkOpen) {
							if i > emitStart {
								out = append(out, thoughtPiece{Text: s.buf[emitStart:i]})
								s.committed = true
							}
							if s.streamCtx.lineCol > 0 {
								s.streamCtx.atLineStart = false
							}
							s.inThink = true
							s.thinkDepth = 1
							s.thinkCtx = newMDState(false, false)
							s.buf = s.buf[i+len(thinkOpen):]
							switched = true
							break
						}
						if !eof && isTagPrefix(s.buf[i:], thinkOpen) {
							if i > emitStart {
								out = append(out, thoughtPiece{Text: s.buf[emitStart:i]})
								s.committed = true
							}
							s.buf = s.buf[i:]
							held = true
							break
						}
					}
				}
				s.streamCtx.stepByte(b)
				i++
			}
			if switched {
				continue
			}
			if held {
				return out
			}
			if emitStart < len(s.buf) {
				out = append(out, thoughtPiece{Text: s.buf[emitStart:]})
				s.committed = true
			}
			s.buf = ""
			return out
		}

		// Inside <think>...</think> reasoning block.
		emitStart := 0
		i := 0
		switched := false
		held := false
		for i < len(s.buf) {
			b := s.buf[i]
			if b == '<' {
				s.thinkCtx.finishRun()
				if !s.thinkCtx.inCode() {
					if strings.HasPrefix(s.buf[i:], thinkClose) {
						s.thinkDepth--
						if s.thinkDepth == 0 {
							if i > emitStart {
								out = append(out, thoughtPiece{Reasoning: s.buf[emitStart:i]})
								s.committed = true
							}
							s.inThink = false
							s.buf = s.buf[i+len(thinkClose):]
							switched = true
							break
						}
						s.thinkCtx.skipTag(thinkClose)
						i += len(thinkClose)
						continue
					}
					if strings.HasPrefix(s.buf[i:], thinkOpen) {
						s.thinkDepth++
						s.thinkCtx.skipTag(thinkOpen)
						i += len(thinkOpen)
						continue
					}
					if !eof && isTagPrefix(s.buf[i:], thinkOpen, thinkClose) {
						if i > emitStart {
							out = append(out, thoughtPiece{Reasoning: s.buf[emitStart:i]})
							s.committed = true
						}
						s.buf = s.buf[i:]
						held = true
						break
					}
				}
			}
			s.thinkCtx.stepByte(b)
			i++
		}
		if switched {
			continue
		}
		if held {
			return out
		}
		if emitStart < len(s.buf) {
			out = append(out, thoughtPiece{Reasoning: s.buf[emitStart:]})
			s.committed = true
		}
		s.buf = ""
		return out
	}
	return out
}

// mdState tracks incremental Markdown code contexts and single-line quoted
// string literals across arbitrary chunk boundaries.
type mdState struct {
	initialized   bool
	trackQuotes   bool
	trackIndented bool

	atLineStart  bool
	lineCol      int
	indentedLine bool

	fenceChar    byte
	fenceLen     int
	closingFence bool
	fenceInfo    int

	inlineLen int

	runChar        byte
	runLen         int
	runAtLineStart bool
	runCol         int

	quoteChar    byte
	quoteEscaped bool

	prev3Byte byte
	prev2Byte byte
	prevByte  byte

	closedInlineCode bool
	closedQuote      bool
}

func newMDState(trackQuotes, trackIndented bool) mdState {
	return mdState{
		initialized:   true,
		trackQuotes:   trackQuotes,
		trackIndented: trackIndented,
		atLineStart:   true,
	}
}

func (m *mdState) inCode() bool {
	return m.fenceChar != 0 || m.fenceInfo > 0 || m.inlineLen > 0 || m.indentedLine
}

func (m *mdState) inCodeBeforeNonSpace() bool {
	if m.inCode() {
		return true
	}
	return m.atLineStart && m.trackIndented && m.lineCol >= 4
}

func (m *mdState) recordByte(b byte) {
	m.prev3Byte = m.prev2Byte
	m.prev2Byte = m.prevByte
	m.prevByte = b
}

func (m *mdState) recordTail(s string) {
	n := len(s)
	switch {
	case n >= 3:
		m.prev3Byte = s[n-3]
		m.prev2Byte = s[n-2]
		m.prevByte = s[n-1]
	case n == 2:
		m.prev3Byte = m.prevByte
		m.prev2Byte = s[0]
		m.prevByte = s[1]
	case n == 1:
		m.recordByte(s[0])
	}
}

func (m *mdState) skipTag(tag string) {
	m.finishRun()
	m.atLineStart = false
	m.quoteEscaped = false
	m.recordTail(tag)
}

func (m *mdState) finishRun() {
	if m.runChar == 0 {
		return
	}
	ch := m.runChar
	n := m.runLen
	atStart := m.runAtLineStart
	col := m.runCol
	m.runChar = 0
	m.runLen = 0
	m.runAtLineStart = false
	m.runCol = 0

	if m.fenceChar != 0 {
		if ch == m.fenceChar && atStart && col <= 3 && n >= m.fenceLen {
			m.closingFence = true
		}
		return
	}
	if ch == '~' {
		if m.inlineLen == 0 && m.fenceInfo == 0 && !m.indentedLine && atStart && col <= 3 && n >= 3 {
			m.fenceChar = '~'
			m.fenceLen = n
		}
		return
	}
	// ch == '`'
	if m.indentedLine {
		return
	}
	if m.inlineLen > 0 {
		if n == m.inlineLen {
			m.inlineLen = 0
			m.closedInlineCode = true
		}
		return
	}
	if m.fenceInfo > 0 {
		openLen := m.fenceInfo
		m.fenceInfo = 0
		if n == openLen {
			m.closedInlineCode = true
		} else {
			m.inlineLen = openLen
		}
		return
	}
	if atStart && col <= 3 && n >= 3 {
		m.fenceInfo = n
		return
	}
	m.inlineLen = n
}

func (m *mdState) stepByte(b byte) {
	m.closedInlineCode = false
	m.closedQuote = false

	if m.runChar != 0 {
		if b == m.runChar {
			m.runLen++
			m.recordByte(b)
			return
		}
		m.finishRun()
	}

	if b == '\r' {
		m.recordByte(b)
		return
	}
	if b == '\n' {
		if m.fenceChar != 0 {
			if m.closingFence {
				m.fenceChar = 0
				m.fenceLen = 0
				m.closingFence = false
			}
		} else if m.fenceInfo > 0 {
			m.fenceChar = '`'
			m.fenceLen = m.fenceInfo
			m.fenceInfo = 0
		} else if m.atLineStart {
			m.inlineLen = 0
		}
		m.atLineStart = true
		m.lineCol = 0
		m.indentedLine = false
		m.quoteChar = 0
		m.quoteEscaped = false
		m.recordByte(b)
		return
	}

	if m.atLineStart {
		if b == ' ' {
			m.lineCol++
			m.recordByte(b)
			return
		}
		if b == '\t' {
			m.lineCol += 4 - (m.lineCol % 4)
			m.recordByte(b)
			return
		}
	}

	if m.fenceChar != 0 {
		if m.closingFence {
			if b != ' ' && b != '\t' {
				m.closingFence = false
			}
			m.atLineStart = false
			m.recordByte(b)
			return
		}
		if m.atLineStart && b == m.fenceChar && m.lineCol <= 3 {
			m.runChar = b
			m.runLen = 1
			m.runAtLineStart = true
			m.runCol = m.lineCol
			m.atLineStart = false
			m.recordByte(b)
			return
		}
		m.atLineStart = false
		m.recordByte(b)
		return
	}

	wasLineStart := m.atLineStart
	col := m.lineCol
	m.atLineStart = false

	if wasLineStart && m.trackIndented && m.inlineLen == 0 && m.fenceInfo == 0 && col >= 4 {
		m.indentedLine = true
	}

	if m.indentedLine {
		m.recordByte(b)
		return
	}

	if m.quoteChar != 0 {
		if m.quoteEscaped {
			m.quoteEscaped = false
		} else if b == '\\' {
			m.quoteEscaped = true
		} else if b == m.quoteChar {
			m.quoteChar = 0
			m.closedQuote = true
		}
		m.recordByte(b)
		return
	}

	if b == '`' {
		m.runChar = '`'
		m.runLen = 1
		m.runAtLineStart = wasLineStart
		m.runCol = col
		m.recordByte(b)
		return
	}

	if b == '~' && wasLineStart && col <= 3 && m.inlineLen == 0 && m.fenceInfo == 0 {
		m.runChar = '~'
		m.runLen = 1
		m.runAtLineStart = true
		m.runCol = col
		m.recordByte(b)
		return
	}

	if m.trackQuotes && m.inlineLen == 0 && m.fenceInfo == 0 {
		if b == '"' {
			m.quoteChar = '"'
			m.quoteEscaped = false
		} else if b == '\'' && m.canOpenSingleQuote() {
			m.quoteChar = '\''
			m.quoteEscaped = false
		}
	}

	m.recordByte(b)
}

func (m *mdState) canOpenSingleQuote() bool {
	if m.prevByte == 0 || !isASCIIWord(m.prevByte) {
		return true
	}
	if isSingleQuotePrefix(m.prevByte) && (m.prev2Byte == 0 || !isASCIIWord(m.prev2Byte)) {
		return true
	}
	if isTwoCharQuotePrefix(m.prev2Byte, m.prevByte) && (m.prev3Byte == 0 || !isASCIIWord(m.prev3Byte)) {
		return true
	}
	return false
}

func isASCIIWord(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isSingleQuotePrefix(b byte) bool {
	switch b {
	case 'r', 'R', 'b', 'B', 'f', 'F', 'u', 'U':
		return true
	default:
		return false
	}
}

func isTwoCharQuotePrefix(a, b byte) bool {
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return (a == 'r' && (b == 'f' || b == 'b')) || (b == 'r' && (a == 'f' || a == 'b'))
}

func hasAnyPrefix(text string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

func hasAnyByte(text string, a, b byte) bool {
	for i := 0; i < len(text); i++ {
		if text[i] == a || text[i] == b {
			return true
		}
	}
	return false
}

func isTagPrefix(text string, tags ...string) bool {
	for _, tag := range tags {
		if len(text) < len(tag) && strings.HasPrefix(tag, text) {
			return true
		}
	}
	return false
}
