package tools

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"tgagent/internal/core"
)

const (
	maxFileReadOutputBytes = 30000
	maxOfficeXMLEntryBytes = 8 * 1024 * 1024  // 8 MB per XML entry guard
	maxPDFBytes            = 25 * 1024 * 1024 // 25 MB PDF read guard
	maxPDFStreamOutBytes   = 4 * 1024 * 1024  // 4 MB per decompressed PDF stream guard
	maxPlainReadBytes      = 2 * 1024 * 1024  // 2 MB plain text read guard
)

// readFileSmart reads a local file cleanly according to its format:
//   - Images (.jpg/.jpeg/.png/.webp/.gif): returns a hint to use view_image.
//   - Office documents (.docx/.xlsx/.pptx): extracts text in pure Go stdlib.
//   - Archives (.zip): lists entries with sizes.
//   - PDF (.pdf): uses pdftotext when available, else pure-Go PDF text extraction.
//   - Plain text / code / JSON / CSV / MD / YAML / XML / HTML: UTF-8 safe text.
//   - Other binary files: concise metadata summary instead of garbled bytes.
func readFileSmart(ctx context.Context, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory (use file_list)", path)
	}
	ext := strings.ToLower(filepath.Ext(path))

	// 1. Images -> point to view_image
	if mime, ok := allowedImageMIME(path); ok {
		return fmt.Sprintf("[圖片檔案: %s (%s, %s)] 請使用 view_image 工具檢視此圖片，參數 path=%q",
			filepath.Base(path), mime, core.FormatBytes(info.Size()), path), nil
	}

	// 2. Office & archive formats (pure Go)
	switch ext {
	case ".docx":
		text, err := extractDOCX(path)
		if err != nil {
			return "", fmt.Errorf("read docx: %w", err)
		}
		return truncateUTF8(text, maxFileReadOutputBytes), nil
	case ".xlsx":
		text, err := extractXLSX(path)
		if err != nil {
			return "", fmt.Errorf("read xlsx: %w", err)
		}
		return truncateUTF8(text, maxFileReadOutputBytes), nil
	case ".pptx":
		text, err := extractPPTX(path)
		if err != nil {
			return "", fmt.Errorf("read pptx: %w", err)
		}
		return truncateUTF8(text, maxFileReadOutputBytes), nil
	case ".zip":
		text, err := extractZIPSummary(path)
		if err != nil {
			return "", fmt.Errorf("read zip: %w", err)
		}
		return truncateUTF8(text, maxFileReadOutputBytes), nil
	case ".pdf":
		text, err := extractPDF(ctx, path, info.Size())
		if err != nil {
			return "", fmt.Errorf("read pdf: %w", err)
		}
		return truncateUTF8(text, maxFileReadOutputBytes), nil
	}

	// 3. Read up to maxPlainReadBytes to inspect text vs binary
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, maxPlainReadBytes))
	if err != nil {
		return "", err
	}

	if len(buf) == 0 {
		return "", nil
	}

	// Detect images without standard extensions via magic bytes
	sniff := http.DetectContentType(buf)
	if strings.HasPrefix(sniff, "image/") {
		return fmt.Sprintf("[圖片檔案: %s (%s, %s)] 請使用 view_image 工具檢視此圖片，參數 path=%q",
			filepath.Base(path), sniff, core.FormatBytes(info.Size()), path), nil
	}

	if !isLikelyText(buf) {
		return fmt.Sprintf("[二進位檔案: %s, 大小: %s, 偵測類型: %s]\n此為非純文字的二進位檔案，未直接輸出原始位元組；如需進一步分析可用 bash 工具（如 file、strings、python3）檢查。",
			filepath.Base(path), core.FormatBytes(info.Size()), sniff), nil
	}

	text := string(buf)
	if info.Size() > int64(len(buf)) && len(text) <= maxFileReadOutputBytes {
		return truncateUTF8(text, maxFileReadOutputBytes) + fmt.Sprintf("\n... (truncated, total %s)", core.FormatBytes(info.Size())), nil
	}
	return truncateUTF8(text, maxFileReadOutputBytes), nil
}

// truncateUTF8 truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n... (truncated, total %d bytes)", len(s))
}

func isLikelyText(b []byte) bool {
	sample := b
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return false
	}
	for len(sample) > 0 && !utf8.Valid(sample) && len(b) > len(sample) {
		sample = sample[:len(sample)-1]
	}
	if !utf8.Valid(sample) {
		return false
	}
	ctrl := 0
	for _, r := range string(sample) {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' && r != '\f' && r != '\b' {
			ctrl++
		}
	}
	return ctrl*10 <= len(sample)
}

// ---------- DOCX ----------

func extractDOCX(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	var docFile *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return "", fmt.Errorf("missing word/document.xml")
	}
	rc, err := docFile.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))
	var sb strings.Builder
	var inText bool
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				sb.WriteByte('\t')
			case "br", "cr":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				sb.WriteByte('\n')
			case "tc":
				sb.WriteByte('\t')
			case "tr":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
	}
	return strings.TrimSpace(collapseBlankLines(sb.String())), nil
}

// ---------- XLSX ----------

func extractXLSX(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	byName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byName[f.Name] = f
	}

	shared, _ := parseXLSXSharedStrings(byName["xl/sharedStrings.xml"])
	sheets := resolveXLSXSheets(byName)
	if len(sheets) == 0 {
		return "", fmt.Errorf("no worksheets found")
	}

	var out strings.Builder
	for i, sh := range sheets {
		f := byName[sh.path]
		if f == nil {
			continue
		}
		rows, err := parseXLSXSheet(f, shared)
		if err != nil {
			continue
		}
		if i > 0 {
			out.WriteString("\n")
		}
		out.WriteString(fmt.Sprintf("=== Sheet: %s ===\n", sh.name))
		for _, row := range rows {
			out.WriteString(strings.Join(row, "\t"))
			out.WriteByte('\n')
		}
	}
	return strings.TrimSpace(out.String()), nil
}

type xlsxSheetRef struct {
	name string
	path string
}

func resolveXLSXSheets(byName map[string]*zip.File) []xlsxSheetRef {
	rels := map[string]string{}
	if rf := byName["xl/_rels/workbook.xml.rels"]; rf != nil {
		if rc, err := rf.Open(); err == nil {
			defer rc.Close()
			dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))
			for {
				tok, err := dec.Token()
				if err != nil {
					break
				}
				if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "Relationship" {
					var id, target string
					for _, a := range se.Attr {
						switch a.Name.Local {
						case "Id":
							id = a.Value
						case "Target":
							target = a.Value
						}
					}
					if id != "" && target != "" {
						target = strings.TrimPrefix(target, "/")
						if !strings.HasPrefix(target, "xl/") {
							target = "xl/" + strings.TrimPrefix(target, "./")
						}
						rels[id] = target
					}
				}
			}
		}
	}

	var sheets []xlsxSheetRef
	if wf := byName["xl/workbook.xml"]; wf != nil {
		if rc, err := wf.Open(); err == nil {
			defer rc.Close()
			dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))
			for {
				tok, err := dec.Token()
				if err != nil {
					break
				}
				if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "sheet" {
					var name, rid string
					for _, a := range se.Attr {
						switch a.Name.Local {
						case "name":
							name = a.Value
						case "id":
							rid = a.Value
						}
					}
					if p, ok := rels[rid]; ok && byName[p] != nil {
						sheets = append(sheets, xlsxSheetRef{name: name, path: p})
					}
				}
			}
		}
	}
	if len(sheets) > 0 {
		return sheets
	}
	var paths []string
	for name := range byName {
		if strings.HasPrefix(name, "xl/worksheets/sheet") && strings.HasSuffix(name, ".xml") {
			paths = append(paths, name)
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		return trailingNumber(paths[i]) < trailingNumber(paths[j])
	})
	for idx, p := range paths {
		sheets = append(sheets, xlsxSheetRef{name: fmt.Sprintf("Sheet%d", idx+1), path: p})
	}
	return sheets
}

func parseXLSXSharedStrings(f *zip.File) ([]string, error) {
	if f == nil {
		return nil, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))
	var out []string
	var inSI, inT bool
	var cur strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				cur.Reset()
			case "t":
				if inSI {
					inT = true
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inT = false
			case "si":
				inSI = false
				out = append(out, cur.String())
			}
		case xml.CharData:
			if inSI && inT {
				cur.Write(t)
			}
		}
	}
	return out, nil
}

func parseXLSXSheet(f *zip.File, shared []string) ([][]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))

	var rows [][]string
	var curRow []string
	var inCell, inVal, inInlineT bool
	var cellType, cellRef string
	var cellBuf strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return rows, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				curRow = curRow[:0]
			case "c":
				inCell = true
				cellType = ""
				cellRef = ""
				cellBuf.Reset()
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "t":
						cellType = a.Value
					case "r":
						cellRef = a.Value
					}
				}
			case "v":
				if inCell {
					inVal = true
				}
			case "t":
				if inCell && cellType == "inlineStr" {
					inInlineT = true
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inVal = false
			case "t":
				inInlineT = false
			case "c":
				if inCell {
					val := cellBuf.String()
					switch cellType {
					case "s":
						if idx, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && idx >= 0 && idx < len(shared) {
							val = shared[idx]
						}
					case "b":
						if strings.TrimSpace(val) == "1" {
							val = "TRUE"
						} else {
							val = "FALSE"
						}
					}
					val = strings.ReplaceAll(val, "\r\n", " ")
					val = strings.ReplaceAll(val, "\n", " ")
					val = strings.ReplaceAll(val, "\t", " ")
					col := xlsxColIndex(cellRef)
					if col >= 0 && col < 256 {
						for len(curRow) < col {
							curRow = append(curRow, "")
						}
					}
					curRow = append(curRow, val)
					inCell = false
				}
			case "row":
				for len(curRow) > 0 && curRow[len(curRow)-1] == "" {
					curRow = curRow[:len(curRow)-1]
				}
				if len(curRow) > 0 {
					cp := make([]string, len(curRow))
					copy(cp, curRow)
					rows = append(rows, cp)
				}
			}
		case xml.CharData:
			if inVal || inInlineT {
				cellBuf.Write(t)
			}
		}
	}
	return rows, nil
}

func xlsxColIndex(ref string) int {
	if ref == "" {
		return -1
	}
	col := 0
	seen := false
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c >= 'A' && c <= 'Z' {
			col = col*26 + int(c-'A'+1)
			seen = true
		} else if c >= 'a' && c <= 'z' {
			col = col*26 + int(c-'a'+1)
			seen = true
		} else {
			break
		}
	}
	if !seen {
		return -1
	}
	return col - 1
}

// ---------- PPTX ----------

func extractPPTX(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	var slides []*zip.File
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "ppt/slides/slide") && strings.HasSuffix(f.Name, ".xml") {
			slides = append(slides, f)
		}
	}
	if len(slides) == 0 {
		return "", fmt.Errorf("no slides found")
	}
	sort.Slice(slides, func(i, j int) bool {
		return trailingNumber(slides[i].Name) < trailingNumber(slides[j].Name)
	})

	var out strings.Builder
	for idx, sf := range slides {
		rc, err := sf.Open()
		if err != nil {
			continue
		}
		dec := xml.NewDecoder(io.LimitReader(rc, maxOfficeXMLEntryBytes))
		var slideText strings.Builder
		var inT bool
		for {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "t" {
					inT = true
				} else if t.Name.Local == "br" {
					slideText.WriteByte('\n')
				}
			case xml.EndElement:
				if t.Name.Local == "t" {
					inT = false
				} else if t.Name.Local == "p" {
					slideText.WriteByte('\n')
				}
			case xml.CharData:
				if inT {
					slideText.Write(t)
				}
			}
		}
		_ = rc.Close()
		txt := strings.TrimSpace(collapseBlankLines(slideText.String()))
		if idx > 0 {
			out.WriteString("\n\n")
		}
		num := trailingNumber(sf.Name)
		if num <= 0 {
			num = idx + 1
		}
		out.WriteString(fmt.Sprintf("=== Slide %d ===\n%s", num, txt))
	}
	return strings.TrimSpace(out.String()), nil
}

// ---------- ZIP ----------

func extractZIPSummary(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[ZIP 壓縮檔: %s, 共 %d 個項目]\n", filepath.Base(path), len(zr.File)))
	const maxList = 200
	for i, f := range zr.File {
		if i >= maxList {
			sb.WriteString(fmt.Sprintf("... (尚有 %d 個項目未列出)\n", len(zr.File)-maxList))
			break
		}
		kind := "file"
		if f.FileInfo().IsDir() {
			kind = "dir"
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s (%s)\n", kind, f.Name, core.FormatBytes(int64(f.UncompressedSize64))))
	}
	return strings.TrimSpace(sb.String()), nil
}

// ---------- PDF ----------

func extractPDF(ctx context.Context, path string, fileSize int64) (string, error) {
	if bin, err := exec.LookPath("pdftotext"); err == nil {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, bin, "-layout", path, "-").Output()
		if err == nil && strings.TrimSpace(string(out)) != "" {
			return strings.TrimSpace(string(out)), nil
		}
	}

	if fileSize > maxPDFBytes {
		return "", fmt.Errorf("pdf too large (%s > %s limit)", core.FormatBytes(fileSize), core.FormatBytes(maxPDFBytes))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := extractPDFTextPureGo(raw)
	if strings.TrimSpace(text) == "" {
		return fmt.Sprintf("[PDF 檔案: %s (%s)] 無法從此 PDF 擷取純文字（可能是掃描圖片型 PDF、已加密或使用特殊字型編碼）。",
			filepath.Base(path), core.FormatBytes(fileSize)), nil
	}
	return text, nil
}

var (
	pdfStreamRe  = regexp.MustCompile("(?s)stream\\r?\\n(.*?)\\r?\\n?endstream")
	pdfBFCharRe  = regexp.MustCompile("(?s)beginbfchar(.*?)endbfchar")
	pdfBFRangeRe = regexp.MustCompile("(?s)beginbfrange(.*?)endbfrange")
	pdfHexPairRe = regexp.MustCompile("<([0-9A-Fa-f]+)>")
)

func extractPDFTextPureGo(raw []byte) string {
	matches := pdfStreamRe.FindAllSubmatchIndex(raw, -1)
	streams := make([][]byte, 0, len(matches))
	for _, m := range matches {
		if len(m) < 4 {
			continue
		}
		data := raw[m[2]:m[3]]
		dictStart := m[0] - 256
		if dictStart < 0 {
			dictStart = 0
		}
		dict := raw[dictStart:m[0]]
		if bytes.Contains(dict, []byte("/FlateDecode")) || (len(data) >= 2 && data[0] == 0x78) {
			if dec, err := zlibDecompressLimited(data, maxPDFStreamOutBytes); err == nil {
				streams = append(streams, dec)
				continue
			}
		}
		streams = append(streams, data)
	}

	cmap := map[string]string{}
	for _, st := range streams {
		if bytes.Contains(st, []byte("beginbfchar")) || bytes.Contains(st, []byte("beginbfrange")) {
			parsePDFCMap(st, cmap)
		}
	}

	var out strings.Builder
	for _, st := range streams {
		if !bytes.Contains(st, []byte("BT")) {
			continue
		}
		if chunk := extractTextFromContentStream(st, cmap); chunk != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(chunk)
		}
	}
	return strings.TrimSpace(collapseBlankLines(out.String()))
}

func zlibDecompressLimited(data []byte, limit int64) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, limit))
}

func parsePDFCMap(st []byte, cmap map[string]string) {
	for _, m := range pdfBFCharRe.FindAllSubmatch(st, -1) {
		hexes := pdfHexPairRe.FindAllSubmatch(m[1], -1)
		for i := 0; i+1 < len(hexes); i += 2 {
			src := strings.ToUpper(string(hexes[i][1]))
			dst := decodePDFHexToString(string(hexes[i+1][1]))
			if src != "" && dst != "" {
				cmap[src] = dst
			}
		}
	}
	for _, m := range pdfBFRangeRe.FindAllSubmatch(st, -1) {
		lines := bytes.Split(m[1], []byte("\n"))
		for _, line := range lines {
			hexes := pdfHexPairRe.FindAllSubmatch(line, -1)
			if len(hexes) < 3 {
				continue
			}
			startVal, err1 := strconv.ParseUint(string(hexes[0][1]), 16, 32)
			endVal, err2 := strconv.ParseUint(string(hexes[1][1]), 16, 32)
			if err1 != nil || err2 != nil || endVal < startVal || endVal-startVal > 512 {
				continue
			}
			width := len(hexes[0][1])
			dstStart, err3 := strconv.ParseUint(string(hexes[2][1]), 16, 32)
			if err3 != nil {
				continue
			}
			for code := startVal; code <= endVal; code++ {
				key := fmt.Sprintf("%0*X", width, code)
				r := rune(dstStart + (code - startVal))
				if utf8.ValidRune(r) {
					cmap[key] = string(r)
				}
			}
		}
	}
}

func decodePDFHexToString(hexStr string) string {
	if len(hexStr)%2 != 0 {
		hexStr += "0"
	}
	b, err := hex.DecodeString(hexStr)
	if err != nil || len(b) == 0 {
		return ""
	}
	if len(b) >= 2 && len(b)%2 == 0 {
		if b[0] == 0xFE && b[1] == 0xFF {
			b = b[2:]
		}
		u16 := make([]uint16, len(b)/2)
		for i := range u16 {
			u16[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		}
		return string(utf16.Decode(u16))
	}
	return string(b)
}

func extractTextFromContentStream(st []byte, cmap map[string]string) string {
	var out strings.Builder
	i := 0
	n := len(st)
	inBT := false

	skipWS := func() {
		for i < n && (st[i] == ' ' || st[i] == '\t' || st[i] == '\r' || st[i] == '\n' || st[i] == '\f') {
			i++
		}
	}

	readLiteral := func() string {
		if i >= n || st[i] != '(' {
			return ""
		}
		i++
		depth := 1
		var buf bytes.Buffer
		for i < n && depth > 0 {
			c := st[i]
			i++
			if c == '\\' && i < n {
				esc := st[i]
				i++
				switch esc {
				case 'n':
					buf.WriteByte('\n')
				case 'r':
					buf.WriteByte('\r')
				case 't':
					buf.WriteByte('\t')
				case 'b':
					buf.WriteByte('\b')
				case 'f':
					buf.WriteByte('\f')
				case '(', ')', '\\':
					buf.WriteByte(esc)
				case '\r':
					if i < n && st[i] == '\n' {
						i++
					}
				case '\n':
				default:
					if esc >= '0' && esc <= '7' {
						oct := int(esc - '0')
						for k := 0; k < 2 && i < n && st[i] >= '0' && st[i] <= '7'; k++ {
							oct = oct*8 + int(st[i]-'0')
							i++
						}
						buf.WriteByte(byte(oct))
					} else {
						buf.WriteByte(esc)
					}
				}
				continue
			}
			if c == '(' {
				depth++
				buf.WriteByte(c)
			} else if c == ')' {
				depth--
				if depth > 0 {
					buf.WriteByte(c)
				}
			} else {
				buf.WriteByte(c)
			}
		}
		return decodePDFLiteralBytes(buf.Bytes(), cmap)
	}

	readHex := func() string {
		if i >= n || st[i] != '<' || (i+1 < n && st[i+1] == '<') {
			return ""
		}
		i++
		var hb strings.Builder
		for i < n && st[i] != '>' {
			c := st[i]
			if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hb.WriteByte(c)
			}
			i++
		}
		if i < n && st[i] == '>' {
			i++
		}
		hexStr := strings.ToUpper(hb.String())
		if len(cmap) > 0 && len(hexStr) > 0 {
			if mapped := applyCMapHex(hexStr, cmap); mapped != "" {
				return mapped
			}
		}
		return decodePDFHexToString(hexStr)
	}

	var pending []string
	for i < n {
		skipWS()
		if i >= n {
			break
		}
		c := st[i]
		if c == '%' {
			for i < n && st[i] != '\n' && st[i] != '\r' {
				i++
			}
			continue
		}
		if c == '(' {
			s := readLiteral()
			if inBT {
				pending = append(pending, s)
			}
			continue
		}
		if c == '<' && (i+1 >= n || st[i+1] != '<') {
			s := readHex()
			if inBT {
				pending = append(pending, s)
			}
			continue
		}
		if c == '[' && inBT {
			i++
			var arr strings.Builder
			for i < n && st[i] != ']' {
				skipWS()
				if i >= n || st[i] == ']' {
					break
				}
				if st[i] == '(' {
					arr.WriteString(readLiteral())
				} else if st[i] == '<' && (i+1 >= n || st[i+1] != '<') {
					arr.WriteString(readHex())
				} else {
					start := i
					for i < n && st[i] != ' ' && st[i] != '\t' && st[i] != '\r' && st[i] != '\n' && st[i] != '(' && st[i] != '<' && st[i] != ']' {
						i++
					}
					if num, err := strconv.ParseFloat(string(st[start:i]), 64); err == nil && num < -180 {
						arr.WriteByte(' ')
					}
				}
			}
			if i < n && st[i] == ']' {
				i++
			}
			pending = append(pending, arr.String())
			continue
		}
		start := i
		for i < n && st[i] != ' ' && st[i] != '\t' && st[i] != '\r' && st[i] != '\n' && st[i] != '\f' && st[i] != '(' && st[i] != '<' && st[i] != '[' && st[i] != ']' {
			i++
		}
		if i == start {
			i++
			continue
		}
		tok := string(st[start:i])
		switch tok {
		case "BT":
			inBT = true
			pending = pending[:0]
		case "ET":
			inBT = false
			pending = pending[:0]
			if out.Len() > 0 && out.String()[out.Len()-1] != '\n' {
				out.WriteByte('\n')
			}
		case "Tj", "TJ", "'", "\"":
			if inBT && len(pending) > 0 {
				if tok == "'" || tok == "\"" {
					out.WriteByte('\n')
				}
				out.WriteString(pending[len(pending)-1])
				pending = pending[:0]
			}
		case "T*", "Td", "TD":
			if inBT && out.Len() > 0 && out.String()[out.Len()-1] != '\n' {
				out.WriteByte('\n')
			}
			pending = pending[:0]
		}
	}
	return out.String()
}

func applyCMapHex(hexStr string, cmap map[string]string) string {
	var sb strings.Builder
	matched := 0
	if len(hexStr)%4 == 0 {
		for j := 0; j < len(hexStr); j += 4 {
			if v, ok := cmap[hexStr[j:j+4]]; ok {
				sb.WriteString(v)
				matched++
			}
		}
		if matched > 0 {
			return sb.String()
		}
	}
	sb.Reset()
	for j := 0; j+2 <= len(hexStr); j += 2 {
		if v, ok := cmap[hexStr[j:j+2]]; ok {
			sb.WriteString(v)
			matched++
		}
	}
	if matched > 0 {
		return sb.String()
	}
	return ""
}

func decodePDFLiteralBytes(b []byte, cmap map[string]string) string {
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF && len(b)%2 == 0 {
		u16 := make([]uint16, (len(b)-2)/2)
		for i := range u16 {
			u16[i] = uint16(b[2+2*i])<<8 | uint16(b[2+2*i+1])
		}
		return string(utf16.Decode(u16))
	}
	if len(cmap) > 0 {
		hexStr := strings.ToUpper(hex.EncodeToString(b))
		if mapped := applyCMapHex(hexStr, cmap); mapped != "" {
			return mapped
		}
	}
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return sb.String()
}

// ---------- Helpers ----------

var trailingNumRe = regexp.MustCompile("(\\d+)\\.xml$")

func trailingNumber(name string) int {
	m := trailingNumRe.FindStringSubmatch(name)
	if len(m) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func collapseBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blanks := 0
	for _, l := range lines {
		t := strings.TrimRight(l, " \t\r")
		if strings.TrimSpace(t) == "" {
			blanks++
			if blanks <= 1 {
				out = append(out, "")
			}
		} else {
			blanks = 0
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}
