package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/glamour/v2"
	"github.com/AlexanderGrooff/mermaid-ascii/pkg/diagram"
	"github.com/AlexanderGrooff/mermaid-ascii/pkg/render"
	adfmarkdown "github.com/ajbeck/adf-to-markdown"
)

func main() {
	in, err := readInput(os.Args[1:], os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "md:", err)
		os.Exit(1)
	}

	if err := run(in, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "md:", err)
		os.Exit(1)
	}
}

// run converts and renders the given Markdown according to the MD_ADF, MD_RAW
// and MD_WORD_WRAP environment variables, writing the result to out.
func run(in []byte, out io.Writer) error {
	if os.Getenv("MD_ADF") == "true" {
		var err error
		in, err = adfToMarkdown(in)
		if err != nil {
			return err
		}
	}

	if os.Getenv("MD_RAW") == "true" {
		fmt.Fprint(out, string(in))
		return nil
	}

	if os.Getenv("MD_ENABLE_FRONT_MATTER") != "true" {
		in = stripFrontMatter(in)
	}

	wordWrap := 80
	if w := os.Getenv("MD_WORD_WRAP"); w != "" {
		if _, err := fmt.Sscanf(w, "%d", &wordWrap); err != nil {
			return fmt.Errorf("invalid MD_WORD_WRAP value: %s", w)
		}
	}

	in, mermaidBlocks := replaceMermaidBlocks(in, wordWrap)

	r, err := glamour.NewTermRenderer(
		glamour.WithWordWrap(wordWrap),
		glamour.WithEnvironmentConfig(),
	)
	if err != nil {
		return err
	}

	rendered, err := r.Render(string(in))
	if err != nil {
		return err
	}

	rendered = restoreMermaidBlocks(rendered, mermaidBlocks)

	fmt.Fprint(out, rendered)

	return nil
}

// readInput returns the Markdown to render. If a file is passed as the first
// argument it is read from disk, otherwise the input is read from stdin.
func readInput(args []string, stdin *os.File) ([]byte, error) {
	if len(args) > 0 {
		//nolint:gosec
		return os.ReadFile(args[0])
	}

	stat, err := stdin.Stat()
	if err != nil {
		return nil, err
	}

	if stat.Mode()&os.ModeCharDevice != 0 {
		return nil, fmt.Errorf("no input: pass a file as argument or pipe text via stdin")
	}

	return io.ReadAll(stdin)
}

// adfToMarkdown converts the given ADF document to Markdown, using the
// github.com/ajbeck/adf-to-markdown package. It returns the converted Markdown
// or an error if the conversion fails.
func adfToMarkdown(adf []byte) ([]byte, error) {
	md, err := adfmarkdown.UnmarshalADF(adf)
	if err != nil {
		return nil, err
	}

	return md, nil
}

// stripFrontMatter removes a leading YAML front matter block from the given
// input. A front matter block starts with a line containing only "---" at the
// very beginning of the input and ends at the next line containing only "---"
// (or "..."). If no valid front matter block is found the input is returned
// unchanged.
func stripFrontMatter(in []byte) []byte {
	// The input must start with the "---" delimiter, optionally preceded by a
	// UTF-8 byte order mark.
	rest := bytes.TrimPrefix(in, []byte{0xEF, 0xBB, 0xBF})
	if !bytes.HasPrefix(rest, []byte("---\n")) && !bytes.HasPrefix(rest, []byte("---\r\n")) {
		return in
	}

	scanner := bufio.NewScanner(bytes.NewReader(rest))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	// Skip the opening delimiter.
	if !scanner.Scan() {
		return in
	}

	var body bytes.Buffer
	closed := false
	for scanner.Scan() {
		line := scanner.Text()
		if !closed {
			if line == "---" || line == "..." {
				closed = true
			}
			continue
		}
		body.WriteString(line)
		body.WriteByte('\n')
	}
	if scanner.Err() != nil || !closed {
		return in
	}

	// Trim leading blank lines left after the front matter block.
	return bytes.TrimLeft(body.Bytes(), "\n")
}

type mermaidBlock struct {
	placeholder string
	rendered    string
}

// replaceMermaidBlocks finds fenced ```mermaid (or ~~~mermaid) code blocks in
// the Markdown input, renders each supported diagram with mermaid-ascii, and
// substitutes a unique placeholder paragraph so Glamour does not word-wrap or
// alter the diagram. Unsupported or invalid diagrams are left untouched so
// Glamour renders them as normal code blocks.
func replaceMermaidBlocks(in []byte, wordWrap int) ([]byte, []mermaidBlock) {
	if !bytes.Contains(bytes.ToLower(in), []byte("mermaid")) {
		return in, nil
	}

	prefix := "MDMERMAIDBLOCK"
	for bytes.Contains(in, []byte(prefix)) {
		prefix += "X"
	}

	var out bytes.Buffer
	var blocks []mermaidBlock

	var (
		inFence    bool
		inMermaid  bool
		fenceChar  byte
		fenceLen   int
		rawLines   []string
		diagramBuf strings.Builder
	)

	lines := strings.SplitAfter(string(in), "\n")
	for _, line := range lines {
		trimmedLine := strings.TrimRight(line, "\r\n")

		if !inFence {
			ch, n, info, ok := parseFenceOpen(trimmedLine)
			if ok {
				inFence = true
				fenceChar = ch
				fenceLen = n

				lang := ""
				if fields := strings.Fields(info); len(fields) > 0 {
					lang = fields[0]
				}

				if strings.EqualFold(lang, "mermaid") {
					inMermaid = true
					rawLines = append(rawLines[:0], line)
					diagramBuf.Reset()
					continue
				}
			}

			out.WriteString(line)
			continue
		}

		if inMermaid {
			rawLines = append(rawLines, line)
			if isFenceClose(trimmedLine, fenceChar, fenceLen) {
				rendered, err := renderMermaid(diagramBuf.String(), wordWrap)
				if err == nil && strings.TrimSpace(rendered) != "" {
					placeholder := fmt.Sprintf("%s%dEND", prefix, len(blocks))
					blocks = append(blocks, mermaidBlock{
						placeholder: placeholder,
						rendered:    strings.TrimRight(rendered, "\n"),
					})
					if out.Len() > 0 && !bytes.HasSuffix(out.Bytes(), []byte("\n\n")) {
						if !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
							out.WriteByte('\n')
						}
						out.WriteByte('\n')
					}
					out.WriteString(placeholder)
					out.WriteString("\n\n")
				} else {
					for _, raw := range rawLines {
						out.WriteString(raw)
					}
				}
				inFence = false
				inMermaid = false
				rawLines = rawLines[:0]
				diagramBuf.Reset()
				continue
			}

			diagramBuf.WriteString(line)
			continue
		}

		out.WriteString(line)
		if isFenceClose(trimmedLine, fenceChar, fenceLen) {
			inFence = false
		}
	}

	if inMermaid {
		for _, raw := range rawLines {
			out.WriteString(raw)
		}
	}

	if len(blocks) == 0 {
		return in, nil
	}

	return out.Bytes(), blocks
}

// parseFenceOpen reports whether line opens a CommonMark fenced code block
// (0-3 leading spaces followed by 3+ backticks or 3+ tildes).
func parseFenceOpen(line string) (byte, int, string, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, "", false
	}

	ch := line[i]
	start := i
	for i < len(line) && line[i] == ch {
		i++
	}
	n := i - start
	if n < 3 {
		return 0, 0, "", false
	}

	info := line[i:]
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}

	return ch, n, strings.TrimSpace(info), true
}

// isFenceClose reports whether line closes an open fenced code block matching
// fenceChar with at least fenceLen characters and no trailing non-whitespace.
func isFenceClose(line string, fenceChar byte, fenceLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	start := i
	for i < len(line) && line[i] == fenceChar {
		i++
	}
	if i-start < fenceLen {
		return false
	}

	return strings.Trim(line[i:], " \t") == ""
}

// renderMermaid renders a Mermaid diagram to Unicode box-drawing art using
// mermaid-ascii's default configuration, setting MaxWidth from wordWrap so
// wide graphs automatically use compact spacing.
func renderMermaid(src string, wordWrap int) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			out = ""
			err = fmt.Errorf("mermaid render panic: %v", r)
		}
	}()

	cfg := diagram.DefaultConfig()
	if wordWrap > 2 {
		cfg.MaxWidth = wordWrap - 2
	} else if wordWrap > 0 {
		cfg.MaxWidth = wordWrap
	}

	return render.RenderDiagram(src, cfg)
}

// restoreMermaidBlocks splices rendered Mermaid diagrams back into Glamour's
// output at each placeholder's position, preserving the document's left margin.
func restoreMermaidBlocks(rendered string, blocks []mermaidBlock) string {
	for _, b := range blocks {
		idx := strings.Index(rendered, b.placeholder)
		if idx < 0 {
			continue
		}

		lineStart := strings.LastIndex(rendered[:idx], "\n") + 1
		lineEnd := strings.Index(rendered[idx:], "\n")
		if lineEnd < 0 {
			lineEnd = len(rendered)
		} else {
			lineEnd += idx
		}

		indentWidth := leadingSpacesWithoutANSI(rendered[lineStart:idx])
		indent := strings.Repeat(" ", indentWidth)

		diagramLines := strings.Split(b.rendered, "\n")
		for i, dl := range diagramLines {
			diagramLines[i] = indent + dl
		}

		rendered = rendered[:lineStart] + strings.Join(diagramLines, "\n") + rendered[lineEnd:]
	}

	return rendered
}

// leadingSpacesWithoutANSI returns the number of leading space characters in s
// after skipping ANSI CSI escape sequences.
func leadingSpacesWithoutANSI(s string) int {
	spaces := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}
		if s[i] == ' ' {
			spaces++
			i++
			continue
		}
		break
	}
	return spaces
}
