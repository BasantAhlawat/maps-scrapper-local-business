package main

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// xlsxBold marks a cell whose text should be bold.
type xlsxBold string

// xlsxSheet is one worksheet. Cells are string, xlsxBold, int or float64.
type xlsxSheet struct {
	name string
	rows [][]any
	// dataTable makes row 1 a bold, frozen header with Excel filter buttons.
	dataTable bool
}

const maxXLSXCellText = 32767

// writeXLSX writes a minimal Excel workbook, so no spreadsheet library is needed.
func writeXLSX(path string, sheets []xlsxSheet) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	zw := zip.NewWriter(f)

	var (
		overrides, workbookSheets, workbookRels, definedNames strings.Builder
	)

	for i, sh := range sheets {
		n := i + 1
		fmt.Fprintf(&overrides, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, n)
		fmt.Fprintf(&workbookSheets, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xmlText(sh.name), n, n)
		fmt.Fprintf(&workbookRels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n)

		if ref := filterRef(sh); ref != "" {
			fmt.Fprintf(&definedNames, `<definedName name="_xlnm._FilterDatabase" localSheetId="%d" hidden="1">'%s'!%s</definedName>`,
				i, xmlText(strings.ReplaceAll(sh.name, "'", "''")), absRef(ref))
		}
	}

	stylesRel := len(sheets) + 1

	files := map[string]string{
		"[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Default Extension="xml" ContentType="application/xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` +
			overrides.String() + `</Types>`,
		"_rels/.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
			`</Relationships>`,
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
			`<sheets>` + workbookSheets.String() + `</sheets>` +
			wrapIfAny("definedNames", definedNames.String()) + `</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + workbookRels.String() +
			fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, stylesRel) +
			`</Relationships>`,
		// Style 0 = normal, style 1 = bold.
		"xl/styles.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
			`<fonts count="2"><font><sz val="11"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
			`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
			`<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>` +
			`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
			`<cellXfs count="2"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` +
			`<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/></cellXfs>` +
			`</styleSheet>`,
	}

	for i, sh := range sheets {
		files[fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1)] = sheetXML(sh)
	}

	for _, name := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/styles.xml"} {
		if err := writeZipFile(zw, name, files[name]); err != nil {
			return err
		}
	}

	for i := range sheets {
		name := fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1)
		if err := writeZipFile(zw, name, files[name]); err != nil {
			return err
		}
	}

	return zw.Close()
}

func writeZipFile(zw *zip.Writer, name, content string) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}

	_, err = w.Write([]byte(content))

	return err
}

func wrapIfAny(tag, inner string) string {
	if inner == "" {
		return ""
	}

	return "<" + tag + ">" + inner + "</" + tag + ">"
}

func sheetXML(sh xlsxSheet) string {
	var b strings.Builder

	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)

	if sh.dataTable {
		b.WriteString(`<sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>`)
	}

	if widths := columnWidths(sh.rows); len(widths) > 0 {
		b.WriteString("<cols>")

		for i, w := range widths {
			fmt.Fprintf(&b, `<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, i+1, i+1, w)
		}

		b.WriteString("</cols>")
	}

	b.WriteString("<sheetData>")

	for r, row := range sh.rows {
		fmt.Fprintf(&b, `<row r="%d">`, r+1)

		for c, v := range row {
			ref := colName(c) + strconv.Itoa(r+1)
			bold := sh.dataTable && r == 0

			switch val := v.(type) {
			case int:
				fmt.Fprintf(&b, `<c r="%s"><v>%d</v></c>`, ref, val)
			case float64:
				fmt.Fprintf(&b, `<c r="%s"><v>%s</v></c>`, ref, strconv.FormatFloat(val, 'f', -1, 64))
			case xlsxBold:
				writeTextCell(&b, ref, string(val), true)
			case string:
				writeTextCell(&b, ref, val, bold)
			}
		}

		b.WriteString("</row>")
	}

	b.WriteString("</sheetData>")

	if ref := filterRef(sh); ref != "" {
		fmt.Fprintf(&b, `<autoFilter ref="%s"/>`, ref)
	}

	b.WriteString("</worksheet>")

	return b.String()
}

func writeTextCell(b *strings.Builder, ref, text string, bold bool) {
	if text == "" {
		return
	}

	style := ""
	if bold {
		style = ` s="1"`
	}

	if len(text) > maxXLSXCellText {
		text = text[:maxXLSXCellText]
	}

	fmt.Fprintf(b, `<c r="%s" t="inlineStr"%s><is><t xml:space="preserve">%s</t></is></c>`, ref, style, xmlText(text))
}

// filterRef is the header+data range for Excel's filter buttons, or "" for none.
func filterRef(sh xlsxSheet) string {
	if !sh.dataTable || len(sh.rows) == 0 || len(sh.rows[0]) == 0 {
		return ""
	}

	return "A1:" + colName(len(sh.rows[0])-1) + strconv.Itoa(len(sh.rows))
}

// absRef turns "A1:S20" into "$A$1:$S$20".
func absRef(ref string) string {
	parts := strings.Split(ref, ":")
	for i, p := range parts {
		split := strings.IndexAny(p, "0123456789")
		parts[i] = "$" + p[:split] + "$" + p[split:]
	}

	return strings.Join(parts, ":")
}

// columnWidths sizes each column to its longest value, within sensible bounds.
func columnWidths(rows [][]any) []float64 {
	const minWidth, maxWidth = 8.0, 60.0

	var widths []float64

	for _, row := range rows {
		for c, v := range row {
			for len(widths) <= c {
				widths = append(widths, minWidth)
			}

			n := float64(len([]rune(fmt.Sprint(v)))) + 2
			if n > widths[c] {
				widths[c] = min(n, maxWidth)
			}
		}
	}

	return widths
}

// colName converts a 0-based column index to Excel letters (0 -> A, 26 -> AA).
func colName(i int) string {
	name := ""

	for i >= 0 {
		name = string(rune('A'+i%26)) + name
		i = i/26 - 1
	}

	return name
}

// xmlText escapes s for XML and drops control characters XML 1.0 forbids.
func xmlText(s string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return -1
		}

		return r
	}, s)

	var b strings.Builder

	_ = xml.EscapeText(&b, []byte(clean))

	return b.String()
}
