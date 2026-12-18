package support

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func readArchive(t *testing.T, raw []byte) (map[string]string, Manifest) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(body)
	}
	var m Manifest
	if err := json.Unmarshal([]byte(files["bundle/manifest.json"]), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	return files, m
}

func record(t *testing.T, m Manifest, name string) FileRecord {
	t.Helper()
	for _, f := range m.Files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("no manifest record for %s in %+v", name, m.Files)
	return FileRecord{}
}

func TestArchiveScrubsAndRecords(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.Add("config.yaml", []byte("user: bob\npassword: hunter2hunter2\n")); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{Appliance: "ilm-1"}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if got := files["bundle/config.yaml"]; strings.Contains(got, "hunter2") || !strings.Contains(got, "user: bob") {
		t.Fatalf("content not redacted as expected: %q", got)
	}
	rec := record(t, m, "config.yaml")
	if rec.Redactions != 1 || rec.Truncated || rec.SizeBytes != int64(len(files["bundle/config.yaml"])) {
		t.Fatalf("unexpected record %+v", rec)
	}
	if m.Appliance != "ilm-1" {
		t.Fatalf("manifest fields lost: %+v", m)
	}
}

func TestArchiveCutsKeepsTail(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	data := "first line\n" + strings.Repeat(line, 120000) + "last line\n"
	if len(data) <= 11<<20 {
		t.Fatalf("input too small: %d", len(data))
	}
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.AddLog("pod.log", []byte(data), nil, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	got := files["bundle/pod.log"]
	if len(got) > MaxFileBytes || len(got) < MaxFileBytes-200 {
		t.Fatalf("kept %d bytes, want just under %d", len(got), MaxFileBytes)
	}
	if !strings.HasSuffix(got, "last line\n") || strings.Contains(got, "first line") {
		t.Fatal("did not keep the tail")
	}
	if got[0] != 'x' || !strings.HasPrefix(got, line[:99]) {
		t.Fatal("cut is not at a line boundary")
	}
	if rec := record(t, m, "pod.log"); !rec.Truncated || rec.SizeBytes != int64(len(got)) {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestArchiveAddLogTruncatedFlag(t *testing.T) {
	since := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.AddLog("pod.log", []byte("hello\n"), &since, true); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	_, m := readArchive(t, buf.Bytes())
	rec := record(t, m, "pod.log")
	if !rec.Truncated || rec.Since == nil || !rec.Since.Equal(since) {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestArchiveTotalCut(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	a.maxTotal = 100
	for _, name := range []string{"a.log", "b.log", "c.log"} {
		if err := a.AddLog(name, []byte(strings.Repeat("y", 60)+"\n"), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if !m.TotalCut {
		t.Fatal("TotalCut not set")
	}
	if _, ok := files["bundle/a.log"]; !ok {
		t.Fatal("first log missing")
	}
	for _, name := range []string{"b.log", "c.log"} {
		if _, ok := files["bundle/"+name]; ok {
			t.Fatalf("%s should have been skipped", name)
		}
		if rec := record(t, m, name); !rec.Truncated || rec.SizeBytes != 0 {
			t.Fatalf("unexpected record for %s: %+v", name, rec)
		}
	}
	if rec := record(t, m, "a.log"); rec.Truncated {
		t.Fatalf("kept log marked truncated: %+v", rec)
	}
}

func TestArchiveManifestLast(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.Add("one.txt", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := a.Add("two.txt", []byte("2")); err != nil {
		t.Fatal(err)
	}
	a.Error("talos", io.ErrUnexpectedEOF)
	if err := a.Close(Manifest{Window: "24h"}); err != nil {
		t.Fatal(err)
	}

	gz, _ := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	want := []string{"bundle/one.txt", "bundle/two.txt", "bundle/manifest.json"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	_, m := readArchive(t, buf.Bytes())
	if len(m.Files) != 2 || m.Window != "24h" {
		t.Fatalf("unexpected manifest %+v", m)
	}
	if len(m.Errors) != 1 || m.Errors[0] != "talos: unexpected EOF" {
		t.Fatalf("errors = %v", m.Errors)
	}
}

func TestArchiveEmptyManifestUsesArrays(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, _ := readArchive(t, buf.Bytes())
	if m := files["bundle/manifest.json"]; !strings.Contains(m, `"files": []`) || !strings.Contains(m, `"errors": []`) {
		t.Fatalf("empty lists should be arrays: %s", m)
	}
}

func TestArchiveScrubsBeforeCut(t *testing.T) {
	key := pemBlock("RSA PRIVATE KEY")
	filler := strings.Repeat("z", MaxFileBytes-70-1) + "\n"
	data := key + filler
	// The cut lands inside the key: BEGIN is dropped but the body and END remain.
	if cut := len(data) - MaxFileBytes; cut <= 0 || cut >= len(key) {
		t.Fatalf("cut %d does not land inside the key", cut)
	}
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.AddLog("pod.log", []byte(data), nil, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, _ := readArchive(t, buf.Bytes())
	if got := files["bundle/pod.log"]; strings.Contains(got, pemBody) || strings.Contains(got, "PRIVATE KEY") {
		t.Fatal("key material survived the cut")
	}
}

func TestArchiveScrubsHeadlessKeyInInput(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.AddLog("pod.log", []byte(pemBody+"\n-----END PRIVATE KEY-----\nnext\n"), nil, true); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if got := files["bundle/pod.log"]; strings.Contains(got, pemBody) || !strings.Contains(got, "next") {
		t.Fatalf("unexpected content %q", got)
	}
	if rec := record(t, m, "pod.log"); rec.Redactions != 1 {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestArchiveScrubsErrors(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	a.Error("talos", errors.New("GET https://admin:s3cretpass@10.0.0.1/x: Authorization: Bearer opaque-tok-123"))
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	_, m := readArchive(t, buf.Bytes())
	if len(m.Errors) != 1 || strings.Contains(m.Errors[0], "s3cretpass") || strings.Contains(m.Errors[0], "opaque-tok-123") || !strings.HasPrefix(m.Errors[0], "talos: ") {
		t.Fatalf("errors = %v", m.Errors)
	}
}

func TestArchiveSkipsEveryLogAfterTotalCut(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	a.maxTotal = 100
	big, small := []byte(strings.Repeat("y", 150)+"\n"), []byte("tiny\n")
	if err := a.AddLog("a.log", big, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := a.AddLog("b.log", small, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if _, ok := files["bundle/b.log"]; ok {
		t.Fatal("small log added after the cut")
	}
	if rec := record(t, m, "b.log"); !rec.Truncated || rec.SizeBytes != 0 {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestArchiveKeepsNonLogFilesAfterTotalCut(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	a.maxTotal = 100
	if err := a.AddLog("a.log", []byte(strings.Repeat("y", 150)+"\n"), nil, false); err != nil {
		t.Fatal(err)
	}
	state := []byte(strings.Repeat("s", 60) + "\n")
	if err := a.Add("talos/node-1/state.yaml", state); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if !m.TotalCut {
		t.Fatal("TotalCut not set")
	}
	if got := files["bundle/talos/node-1/state.yaml"]; got != string(state) {
		t.Fatalf("node state after the cut %q, want it kept", got)
	}
	if rec := record(t, m, "talos/node-1/state.yaml"); rec.Truncated || rec.SizeBytes != int64(len(state)) {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestArchiveKeepsLargeNonLogFilesWhole(t *testing.T) {
	items := make([]string, 0, 120000)
	for range 120000 {
		items = append(items, strings.Repeat("o", 90))
	}
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= MaxFileBytes {
		t.Fatalf("input too small: %d", len(data))
	}
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	if err := a.Add("kubernetes/ilm/events.json", data); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if !json.Valid([]byte(files["bundle/kubernetes/ilm/events.json"])) {
		t.Error("a large JSON file no longer parses")
	}
	if rec := record(t, m, "kubernetes/ilm/events.json"); rec.Truncated || rec.SizeBytes != int64(len(data)) {
		t.Errorf("unexpected record %+v", rec)
	}
}

func TestDropPartialFirstLineDropsTheIndentedLinesAfterIt(t *testing.T) {
	in := "ST-ONE\n  SECOND\n\tTHIRD\nnext: kept\n  indented kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "next: kept\n  indented kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
}

func TestDropPartialFirstLineDropsOrphanedJSONCollectionContent(t *testing.T) {
	in := "ST-ONE\n\"ARRAYSECRET\",\n42,\n-1\ntrue,\nnull\n{\n\"password\": \"x\"\n},\n],\n, \"user\": \"admin\"}\n" +
		"{\"msg\": \"started\"}\nnext: kept\n\"quoted\" kept\n"
	want := "{\"msg\": \"started\"}\nnext: kept\n\"quoted\" kept\n"
	if got := string(DropPartialFirstLine([]byte(in))); got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n{\"value\":\"ARRAYSECRET\"},\n[\"ARRAYSECRET\"],\n{\"value\":\"LASTSECRET\"}\n],\n" +
		"[\"ARRAYSECRET\"]\n}\n{\"msg\": \"started\"}\n[INFO] kept\n[2026-12-17 12:00:00] kept\n"
	want = "{\"msg\": \"started\"}\n[INFO] kept\n[2026-12-17 12:00:00] kept\n"
	if got := string(DropPartialFirstLine([]byte(in))); got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	for _, in := range []string{"ST-ONE\n[INFO] kept\n", "ST-ONE\n[2026-12-17 12:00:00] kept\n", "ST-ONE\n{\"msg\": \"kept\"}\nnext\n"} {
		if got, want := string(DropPartialFirstLine([]byte(in))), strings.TrimPrefix(in, "ST-ONE\n"); got != want {
			t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
		}
	}
	in = "ST-ONE\n[\n\"NESTEDSECRET\",\n\"OTHER\"\n]\n],\n[INFO] kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "[INFO] kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n{\"value\":\n\"NESTEDSECRET\"},\n[\"OTHERSECRET\",\n\"MORE\"]\n],\n[INFO] kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "[INFO] kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n[ \"NESTEDSECRET\" ],\n[\t{\"value\": \"OTHER\"} ]\n],\n[ INFO ] kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "[ INFO ] kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n[123456, \"NESTEDSECRET\"],\n[ true,\n\"OTHER\"]\n[null],\n\"ORPHAN\",\n[-1.5e3 ]\n],\n[2026-12-17 12:00:00] kept\n[42 apples] kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "[2026-12-17 12:00:00] kept\n[42 apples] kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n[],\n[ ],\n\"EMPTYSECRET\"\n],\n[INFO] kept\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "[INFO] kept\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n{\"value\":\"LASTSECRET\"}]}\n[\"MORESECRET\"]]\n{\"msg\": \"kept\"}\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "{\"msg\": \"kept\"}\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n{\"value\":\"LASTSECRET\"}\n\n \n]}\n{\"msg\": \"kept\"}\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "{\"msg\": \"kept\"}\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n{\"value\":\"FIRSTSECRET\"}\n,\n{\"value\":\"OTHER\"}\n]\n{\"msg\": \"kept\"}\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "{\"msg\": \"kept\"}\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
	in = "ST-ONE\n\"ARRAYSECRET\"\n2026-12-17 12:00:00 INFO started\n"
	if got, want := string(DropPartialFirstLine([]byte(in))), "2026-12-17 12:00:00 INFO started\n"; got != want {
		t.Errorf("DropPartialFirstLine(%q) = %q, want %q", in, got, want)
	}
}

func TestDropPartialFirstLineIsLinearInBlankLines(t *testing.T) {
	in := append([]byte("ST-ONE\n"), bytes.Repeat([]byte("\n"), 1<<20)...)
	start := time.Now()
	if got := DropPartialFirstLine(in); len(got) != 0 {
		t.Errorf("DropPartialFirstLine of blank lines kept %d bytes", len(got))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("DropPartialFirstLine of 1 MiB of blank lines took %v", elapsed)
	}
}

func TestArchiveScrubsTheManifest(t *testing.T) {
	const known = `Kn0wn"Secret\Value`
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber([][]byte{[]byte(known)}))
	if err := a.Add("logs/"+known+".log", []byte("started\n")); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(Manifest{Appliance: "ilm-1", Versions: map[string]string{"talos": "v1.0 " + known}}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if manifest := files["bundle/manifest.json"]; strings.Contains(manifest, "Kn0wn") || m.Appliance != "ilm-1" {
		t.Errorf("the manifest keeps the known value or loses its fields: %s", manifest)
	}
}

func TestArchiveScrubsEntryNamesAsTheManifestDoes(t *testing.T) {
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber([][]byte{[]byte("Kn0wnValueOne"), []byte("Kn0wnValueTwo")}))
	for _, name := range []string{"logs/Kn0wnValueOne.log", "logs/Kn0wnValueTwo.log", "logs/plain.log"} {
		if err := a.Add(name, []byte("started\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	files, m := readArchive(t, buf.Bytes())
	if len(m.Files) != 3 {
		t.Fatalf("files = %+v", m.Files)
	}
	for _, rec := range m.Files {
		if _, ok := files["bundle/"+rec.Name]; !ok || strings.Contains(rec.Name, "Kn0wn") {
			t.Errorf("manifest name %q has no entry or keeps a known value; entries %v", rec.Name, slices.Collect(maps.Keys(files)))
		}
	}
	if m.Files[0].Name == m.Files[1].Name {
		t.Errorf("two files share the name %q", m.Files[0].Name)
	}
}
