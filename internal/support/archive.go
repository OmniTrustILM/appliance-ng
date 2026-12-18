package support

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxFileBytes is the most one log keeps; a longer one is cut to its newest lines.
	MaxFileBytes = 10 << 20
	// LogContextBytes is how much of a log before its newest MaxFileBytes is read and scrubbed with it, so that a
	// value whose key lies before the cut is still found.
	LogContextBytes = 1 << 20
	// MaxTotalBytes is the most a bundle holds before compression. Every file added counts toward it, but only logs
	// are left out once it is reached; the other files are always kept.
	MaxTotalBytes = 200 << 20

	manifestName = "manifest.json"
)

// FileRecord describes one file of a bundle in the manifest.
type FileRecord struct {
	Name       string     `json:"name"`
	SizeBytes  int64      `json:"sizeBytes"`
	Redactions int        `json:"redactions"`
	Truncated  bool       `json:"truncated"`
	Since      *time.Time `json:"since,omitempty"`
}

// Manifest describes a bundle: how it was requested, what it holds and what was left out.
type Manifest struct {
	Appliance       string            `json:"appliance"`
	Created         time.Time         `json:"created"`
	Window          string            `json:"window"`
	From            *time.Time        `json:"from,omitempty"`
	IncludeILMLogs  bool              `json:"includeIlmLogs"`
	Encrypted       bool              `json:"encrypted"`
	Versions        map[string]string `json:"versions"`
	DebugComponents []string          `json:"debugComponents"`
	Files           []FileRecord      `json:"files"`
	Errors          []string          `json:"errors"`
	TotalCut        bool              `json:"totalCut"`
}

// Archive writes scrubbed files to a gzip-compressed tar stream, followed by the manifest.
type Archive struct {
	gz       *gzip.Writer
	tw       *tar.Writer
	root     string
	scrub    *Scrubber
	created  time.Time
	maxTotal int64
	// partBytes is the most one part of a file added line by line holds.
	partBytes int64
	total     int64
	cut       bool
	files     []FileRecord
	errors    []string
	names     map[string]bool
}

// NewArchive returns an Archive that writes to w and places every file under root.
func NewArchive(w io.Writer, root string, s *Scrubber) *Archive {
	gz := gzip.NewWriter(w)
	return &Archive{
		gz: gz, tw: tar.NewWriter(gz), root: root, scrub: s,
		created: time.Now().UTC(), maxTotal: MaxTotalBytes, partBytes: MaxFileBytes, names: map[string]bool{},
	}
}

// Add scrubs data and writes it whole as name, so that structured content stays parseable. Neither cap applies.
func (a *Archive) Add(name string, data []byte) error {
	return a.add(FileRecord{Name: name}, data, false)
}

// AddLog is Add for a log, which keeps the newest MaxFileBytes and which the total cap applies to. The log is scrubbed
// whole before it is cut, so data should hold up to LogContextBytes more than it keeps. It records since, and
// truncated when the caller already dropped older bytes.
func (a *Archive) AddLog(name string, data []byte, since *time.Time, truncated bool) error {
	return a.add(FileRecord{Name: name, Since: since, Truncated: truncated}, data, true)
}

// AddLines adds the lines that lines passes to its add function as name, scrubbing one line at a time, so that a long
// file of lines, such as the audit history, is never held whole. It is written in parts of at most partBytes, the
// second named name-2 and so on. Neither cap applies.
func (a *Archive) AddLines(name string, lines func(add func(line []byte) error) error) error {
	var part []byte
	redactions, parts := 0, 0
	flush := func() error {
		parts++
		err := a.put(FileRecord{Name: a.entryName(name), Redactions: redactions}, part)
		part, redactions = part[:0], 0
		return err
	}
	err := lines(func(line []byte) error {
		out, n := a.scrub.Scrub(line)
		if len(part) > 0 && int64(len(part)+len(out)+1) > a.partBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		part = append(append(part, out...), '\n')
		redactions += n
		return nil
	})
	if err != nil {
		return err
	}
	if len(part) > 0 || parts == 0 {
		return flush()
	}
	return nil
}

// Error records a part of the bundle that could not be collected.
func (a *Archive) Error(part string, err error) {
	msg, _ := a.scrub.Scrub([]byte(fmt.Sprintf("%s: %v", part, err)))
	a.errors = append(a.errors, string(msg))
}

// Close writes the manifest, with the files and errors recorded so far, and ends the stream.
func (a *Archive) Close(m Manifest) error {
	m.Files = append([]FileRecord{}, a.files...)
	m.Errors = append([]string{}, a.errors...)
	if m.DebugComponents == nil {
		m.DebugComponents = []string{}
	}
	m.TotalCut = a.cut
	a.scrubManifest(&m)
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	if err := a.write(manifestName, body); err != nil {
		return err
	}
	if err := a.tw.Close(); err != nil {
		return fmt.Errorf("close tar: %w", err)
	}
	if err := a.gz.Close(); err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}
	return nil
}

// scrubManifest scrubs the text of m that the collector did not scrub: its versions and components.
// Scrubbing each value before m is encoded keeps the manifest valid JSON.
func (a *Archive) scrubManifest(m *Manifest) {
	m.Appliance, m.Window = a.scrubbed(m.Appliance), a.scrubbed(m.Window)
	if m.Versions != nil {
		versions := make(map[string]string, len(m.Versions))
		for k, v := range m.Versions {
			versions[a.scrubbed(k)] = a.scrubbed(v)
		}
		m.Versions = versions
	}
	components := make([]string, len(m.DebugComponents))
	for i, c := range m.DebugComponents {
		components[i] = a.scrubbed(c)
	}
	m.DebugComponents = components
}

// entryName returns name scrubbed, with a numeric suffix before its extension when another file already has it.
func (a *Archive) entryName(name string) string {
	name = a.scrubbed(name)
	ext := path.Ext(name)
	unique := name
	for n := 2; a.names[unique]; n++ {
		unique = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(name, ext), n, ext)
	}
	a.names[unique] = true
	return unique
}

func (a *Archive) scrubbed(v string) string {
	out, _ := a.scrub.Scrub([]byte(v))
	return string(out)
}

func (a *Archive) add(rec FileRecord, data []byte, capped bool) error {
	rec.Name = a.entryName(rec.Name)
	if capped && rec.Truncated {
		data = DropPartialFirstLine(data)
	}
	data, rec.Redactions = a.scrub.Scrub(data)
	if capped && len(data) > MaxFileBytes {
		data, rec.Truncated = DropPartialFirstLine(data[len(data)-MaxFileBytes:]), true
	}
	if capped && (a.cut || a.total+int64(len(data)) > a.maxTotal) {
		a.cut = true
		rec.Truncated, rec.SizeBytes, rec.Redactions = true, 0, 0
		a.files = append(a.files, rec)
		return nil
	}
	return a.put(rec, data)
}

// put writes data as the file rec names and records it.
func (a *Archive) put(rec FileRecord, data []byte) error {
	if err := a.write(rec.Name, data); err != nil {
		return err
	}
	rec.SizeBytes = int64(len(data))
	a.total += rec.SizeBytes
	a.files = append(a.files, rec)
	return nil
}

func (a *Archive) write(name string, data []byte) error {
	hdr := &tar.Header{
		Name: path.Join(a.root, name), Mode: 0o600, Size: int64(len(data)),
		ModTime: a.created, Typeflag: tar.TypeReg,
	}
	if err := a.tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write header of %s: %w", name, err)
	}
	if _, err := a.tw.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// DropPartialFirstLine drops the first line of a log whose start was cut away, its newline included, and the indented
// lines, sequence items, blank lines, comments and orphaned JSON collection content after it: what is left of it could
// hide the start of a secret from the scrubber, and the lines after it may go on with a value whose key was cut away. A
// log of only such lines is dropped whole.
func DropPartialFirstLine(data []byte) []byte {
	for first := true; first || goesOnWithACutValue(data); first = false {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return nil
		}
		data = data[i+1:]
	}
	return data
}

// jsonCollectionContent matches a line that looks like the inside or end of a multi-line JSON array or object: one
// that starts with a string, a closing bracket or brace, or a comma, an opening bracket or brace left open, or a lone
// scalar. A complete single-line JSON record such as {"msg": "started"} does not match.
var jsonCollectionContent = regexp.MustCompile(`^[ \t]*(?:["\]},]|[\[{][ \t]*\r?$|(?:-?\d[\d.eE+-]*|true|false|null),?[ \t]*\r?$)`)

// goesOnWithACutValue reports whether the line that data starts with may go on with a value whose key was cut away: an
// indented, blank or comment line, a sequence item, or JSON collection content.
func goesOnWithACutValue(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	line, rest, _ := bytes.Cut(data, []byte("\n"))
	return strings.IndexByte(" \t\r\n#", data[0]) >= 0 || bytes.HasPrefix(data, []byte("- ")) ||
		jsonCollectionContent.Match(line) || nestedCollectionItem(line, rest)
}

// nestedCollectionItem reports whether a line that starts with an object or array is an item of a collection around
// it: one that is not a JSON value on its own, as an item with a comma, an item left open to go on on the next line or
// one that closes the collection around it is not, or whose collection goes on in the lines after it, past blank ones,
// with a comma or its closing bracket or brace. A complete JSON log record is a JSON value on its own, and a [INFO]
// log line starts with a word.
func nestedCollectionItem(line, rest []byte) bool {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' && !jsonArrayStart(line) {
		return false
	}
	if !json.Valid(line) {
		return true
	}
	next := bytes.TrimLeft(rest, " \t\r\n")
	return len(next) > 0 && strings.IndexByte(",]}", next[0]) >= 0
}

// jsonScalarItem matches the start of a JSON array's first item that is a number, true, false or null: a complete
// value followed by a comma or the closing bracket, which a timestamp such as 2026-12-17 is not.
var jsonScalarItem = regexp.MustCompile(`^(?:-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null)[ \t]*[,\]]`)

// jsonArrayStart reports whether line opens a JSON array, whitespace after its bracket allowed, unlike a log line
// such as [INFO] started or [2026-12-17 12:00:00] started.
func jsonArrayStart(line []byte) bool {
	if len(line) == 0 || line[0] != '[' {
		return false
	}
	rest := bytes.TrimLeft(line[1:], " \t")
	return len(rest) > 0 && (strings.IndexByte(`"{[]`, rest[0]) >= 0 || jsonScalarItem.Match(rest))
}
