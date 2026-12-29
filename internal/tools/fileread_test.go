package tools

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/core"
)

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFileReadFormats(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	txt := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(txt, []byte("hello 世界\nsecond line"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readFileSmart(ctx, txt)
	if err != nil || !strings.Contains(got, "hello 世界") {
		t.Fatalf("txt = %q err=%v", got, err)
	}

	docx := filepath.Join(dir, "a.docx")
	writeZip(t, docx, map[string]string{
		"word/document.xml": `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>第一段</w:t></w:r></w:p><w:p><w:r><w:t>Second paragraph</w:t></w:r></w:p></w:body></w:document>`,
	})
	got, err = readFileSmart(ctx, docx)
	if err != nil || !strings.Contains(got, "第一段") || !strings.Contains(got, "Second paragraph") {
		t.Fatalf("docx = %q err=%v", got, err)
	}

	xlsx := filepath.Join(dir, "a.xlsx")
	writeZip(t, xlsx, map[string]string{
		"xl/workbook.xml":            `<?xml version="1.0"?><workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="銷售" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?><Relationships><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<?xml version="1.0"?><sst><si><t>品名</t></si><si><t>蘋果</t></si></sst>`,
		"xl/worksheets/sheet1.xml":   `<?xml version="1.0"?><worksheet><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1"><v>12</v></c></row><row r="2"><c r="A2" t="s"><v>1</v></c><c r="C2"><v>3</v></c></row></sheetData></worksheet>`,
	})
	got, err = readFileSmart(ctx, xlsx)
	if err != nil || !strings.Contains(got, "=== Sheet: 銷售 ===") || !strings.Contains(got, "品名	12") || !strings.Contains(got, "蘋果		3") {
		t.Fatalf("xlsx = %q err=%v", got, err)
	}

	pptx := filepath.Join(dir, "a.pptx")
	writeZip(t, pptx, map[string]string{
		"ppt/slides/slide1.xml": `<?xml version="1.0"?><p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>封面標題</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide2.xml": `<?xml version="1.0"?><p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>第二頁內容</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	got, err = readFileSmart(ctx, pptx)
	if err != nil || !strings.Contains(got, "封面標題") || !strings.Contains(got, "第二頁內容") || strings.Index(got, "封面標題") > strings.Index(got, "第二頁內容") {
		t.Fatalf("pptx = %q err=%v", got, err)
	}

	zp := filepath.Join(dir, "a.zip")
	writeZip(t, zp, map[string]string{"readme.txt": "hi", "dir/data.csv": "a,b"})
	got, err = readFileSmart(ctx, zp)
	if err != nil || !strings.Contains(got, "readme.txt") || !strings.Contains(got, "dir/data.csv") {
		t.Fatalf("zip = %q err=%v", got, err)
	}

	img := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(img, []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = readFileSmart(ctx, img)
	if err != nil || !strings.Contains(got, "view_image") {
		t.Fatalf("image hint = %q err=%v", got, err)
	}

	bin := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(bin, []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 0x00}, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = readFileSmart(ctx, bin)
	if err != nil || !strings.Contains(got, "二進位檔案") || strings.ContainsRune(got, 0) {
		t.Fatalf("binary = %q err=%v", got, err)
	}

	long := filepath.Join(dir, "long.txt")
	payload := strings.Repeat("漢", 20000)
	if err := os.WriteFile(long, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = readFileSmart(ctx, long)
	if err != nil || !utf8.ValidString(got) || !strings.Contains(got, "truncated") {
		t.Fatalf("utf8 truncation invalid or missing marker: valid=%v err=%v len=%d", utf8.ValidString(got), err, len(got))
	}
}

func TestFileReadPDFPureGoAndHost(t *testing.T) {
	dir := t.TempDir()
	pdf := filepath.Join(dir, "sample.pdf")
	content := "BT /F1 12 Tf 72 720 Td (Hello PDF) Tj ET"
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	buf.WriteString("1 0 obj<< /Length " + itoa(len(content)) + " >>\nstream\n")
	buf.WriteString(content)
	buf.WriteString("\nendstream\nendobj\n%%EOF\n")
	if err := os.WriteFile(pdf, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	pure := extractPDFTextPureGo(buf.Bytes())
	if !strings.Contains(pure, "Hello PDF") {
		t.Fatalf("pure-go pdf = %q", pure)
	}
	got, err := readFileSmart(context.Background(), pdf)
	if err != nil || !strings.Contains(got, "Hello PDF") {
		t.Fatalf("file_read pdf = %q err=%v", got, err)
	}

	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write([]byte("BT (Compressed PDF) Tj ET"))
	_ = zw.Close()
	var pdf2 bytes.Buffer
	pdf2.WriteString("%PDF-1.4\n2 0 obj<< /Filter /FlateDecode /Length 1 >>\nstream\n")
	pdf2.Write(zbuf.Bytes())
	pdf2.WriteString("\nendstream\nendobj\n%%EOF\n")
	if !strings.Contains(extractPDFTextPureGo(pdf2.Bytes()), "Compressed PDF") {
		t.Fatalf("flate pdf = %q", extractPDFTextPureGo(pdf2.Bytes()))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestReadableMediaPathAndCoreTool(t *testing.T) {
	data := t.TempDir()
	media := filepath.Join(data, "media", "acct")
	if err := os.MkdirAll(media, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(media, "1_2_note.txt")
	if err := os.WriteFile(p, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(data, "master.key")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Deps{DataDir: data}
	if got, err := d.checkReadablePath(p); err != nil || got != p {
		t.Fatalf("media readable = %q err=%v", got, err)
	}
	if _, err := d.checkReadablePath(secret); err == nil {
		t.Fatal("master.key should stay blocked")
	}
	found := false
	for _, n := range fullAccessCoreToolNames {
		if n == "tg_download_media" {
			found = true
		}
	}
	if !found {
		t.Fatal("tg_download_media not in fullAccessCoreToolNames")
	}
	spec := specByName(t, "tg_download_media")
	if spec.Name != "tg_download_media" {
		t.Fatal("tg_download_media not registered")
	}
	_ = core.FormatBytes(1)
}
