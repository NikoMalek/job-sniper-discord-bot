package cv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// makeTestPDF construye un PDF mínimo válido con numPages páginas. Los objetos
// están ordenados (Catálogo → Páginas → Páginas hoja) y el tráiler apunta al
// catálogo, para que el contador propio de páginas pueda recorrer el árbol.
func makeTestPDF(numPages int) []byte {
	var buf bytes.Buffer
	objOffsets := make(map[int]int)

	writeObj := func(num int, content string) {
		objOffsets[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.WriteString(content)
		buf.WriteString("\nendobj\n")
	}

	buf.WriteString("%PDF-1.4\n")
	writeObj(1, fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R >>"))

	kids := make([]string, numPages)
	for i := 0; i < numPages; i++ {
		kids[i] = fmt.Sprintf("%d 0 R", 3+i)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids[%s] /Count %d >>",
		strings.Join(kids, " "), numPages))

	for i := 0; i < numPages; i++ {
		writeObj(3+i, fmt.Sprintf("<< /Type /Page /Parent 2 0 R >>"))
	}

	xrefOffset := buf.Len()
	buf.WriteString("xref\n")
	fmt.Fprintf(&buf, "0 %d\n", numPages+2)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= numPages+1; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", objOffsets[i])
	}
	buf.WriteString("trailer\n")
	fmt.Fprintf(&buf, "<< /Size %d /Root 1 0 R >>\n", numPages+2)
	buf.WriteString("startxref\n")
	fmt.Fprintf(&buf, "%d\n", xrefOffset)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func TestValidatePDFPages(t *testing.T) {
	onePage := makeTestPDF(1)
	if !bytes.HasPrefix(onePage, pdfSignature) {
		t.Fatal("PDF sintético no empieza por %PDF-")
	}
	pages, err := ValidatePDF(onePage)
	if err != nil {
		t.Fatalf("ValidatePDF(1 página) inesperado error: %v", err)
	}
	if pages != 1 {
		t.Errorf("páginas = %d, quiere 1", pages)
	}

	fourPages := makeTestPDF(4)
	_, err = ValidatePDF(fourPages)
	if !errors.Is(err, ErrTooManyPages) {
		t.Errorf("ValidatePDF(4 páginas) = %v, quiere ErrTooManyPages", err)
	}

	noPDF := []byte("esto no es un pdf")
	_, err = ValidatePDF(noPDF)
	if !errors.Is(err, ErrInvalidPDF) {
		t.Errorf("ValidatePDF(no PDF) = %v, quiere ErrInvalidPDF", err)
	}

	empty := []byte{}
	_, err = ValidatePDF(empty)
	if !errors.Is(err, ErrInvalidPDF) {
		t.Errorf("ValidatePDF(vacío) = %v, quiere ErrInvalidPDF", err)
	}
}

func TestDownloadAttachmentRechazaHostNoCDN(t *testing.T) {
	ctx := context.Background()
	_, err := DownloadAttachment(ctx, nil, "https://evil.example.com/adjunto.pdf")
	if !errors.Is(err, ErrNotCDN) {
		t.Errorf("descarga de host no CDN = %v, quiere ErrNotCDN", err)
	}

	_, err = DownloadAttachment(ctx, nil, "http://cdn.discordapp.com/adjunto.pdf")
	if !errors.Is(err, ErrNotCDN) {
		t.Errorf("descarga http (no https) = %v, quiere ErrNotCDN", err)
	}
}
