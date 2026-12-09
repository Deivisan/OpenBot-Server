package files

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveGeneratedCopiesIntoStore(t *testing.T) {
	s := New(t.TempDir())
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "report.pdf")
	if err := os.WriteFile(src, []byte("pdf-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	summary, sha, fault := s.SaveGenerated(src)
	if fault != nil {
		t.Fatalf("SaveGenerated: %v", fault)
	}
	if summary["name"] != "report.pdf" || summary["mimeType"] != "application/pdf" {
		t.Fatalf("summary = %v, want report.pdf/application/pdf", summary)
	}
	if sha == "" {
		t.Fatalf("sha = %q, want the stored hash", sha)
	}
	// The source file survives: generated files are copied, not
	// moved (Bun stageGenerated copies into the managed dir).
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source file gone after SaveGenerated: %v", err)
	}
	id, _ := summary["id"].(string)
	draft, err := s.Resolve(id)
	if err != nil {
		t.Fatalf("Resolve saved id: %v", err)
	}
	if draft.Name != "report.pdf" || draft.Mime != "application/pdf" {
		t.Fatalf("draft = %+v, want report.pdf/application/pdf", draft)
	}
	if got, ok := s.AttachmentSHA256(id); !ok || got != sha {
		t.Fatalf("AttachmentSHA256 = %q, %v, want %q", got, ok, sha)
	}
}

func TestSaveGeneratedRejectsNonFiles(t *testing.T) {
	s := New(t.TempDir())
	if _, _, fault := s.SaveGenerated(filepath.Join(t.TempDir(), "missing.png")); fault == nil {
		t.Fatalf("missing source fault = nil, want a fault")
	}
	if _, _, fault := s.SaveGenerated(t.TempDir()); fault == nil {
		t.Fatalf("directory source fault = nil, want a fault")
	}
}

func TestSaveGeneratedMimeByExtension(t *testing.T) {
	s := New(t.TempDir())
	srcDir := t.TempDir()
	cases := map[string]string{
		"a.png": "image/png", "a.jpg": "image/jpeg", "a.jpeg": "image/jpeg",
		"a.gif": "image/gif", "a.webp": "image/webp", "a.avif": "image/avif",
		"a.mp3": "audio/mpeg", "a.mov": "video/quicktime", "a.mp4": "video/mp4",
		"a.zip": "application/zip", "a.pdf": "application/pdf",
		"a.docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"a.md":   "text/markdown", "a.txt": "text/plain", "a.csv": "text/csv",
		"a.bin": "application/octet-stream",
	}
	for name, want := range cases {
		src := filepath.Join(srcDir, name)
		if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		summary, _, fault := s.SaveGenerated(src)
		if fault != nil {
			t.Fatalf("SaveGenerated(%s): %v", name, fault)
		}
		if summary["mimeType"] != want {
			t.Fatalf("SaveGenerated(%s) mimeType = %v, want %s", name, summary["mimeType"], want)
		}
	}
}

func TestAttachmentSHA256Unknown(t *testing.T) {
	s := New(t.TempDir())
	if sha, ok := s.AttachmentSHA256("00000000-0000-0000-0000-000000000000"); ok || sha != "" {
		t.Fatalf("AttachmentSHA256 unknown = %q, %v, want empty/false", sha, ok)
	}
}
