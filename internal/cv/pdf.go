// Package cv implementa la subida, extracción y gestión del CV del usuario
// (Parte 3). El PDF se mantiene solo en memoria y nunca se persiste en disco.
package cv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// maxPDFSize es el tamaño máximo permitido del PDF adjunto (5 MB).
	maxPDFSize = 5 << 20
	// maxPDFPages es el número máximo de páginas del PDF (3).
	maxPDFPages = 3
	// pdfDownloadTimeout es el plazo para descargar el adjunto.
	pdfDownloadTimeout = 20 * time.Second
	// cdnHost es el único host autorizado para descargar adjuntos de Discord.
	cdnHost = "cdn.discordapp.com"
	// maxUploadsPerDay es el tope de subidas de CV por usuario y día.
	maxUploadsPerDay = 3
)

var pdfSignature = []byte("%PDF-")

var (
	ErrNoAttachment  = errors.New("cv: no se adjuntó ningún archivo")
	ErrNotCDN        = errors.New("cv: el adjunto no se aloja en cdn.discordapp.com")
	ErrInvalidPDF    = errors.New("cv: el archivo no es un PDF válido (firma %PDF- ausente)")
	ErrPDFLarge      = errors.New("cv: el PDF supera los 5 MB")
	ErrTooManyPages  = errors.New("cv: el PDF supera las 3 páginas permitidas")
	ErrCannotCount   = errors.New("cv: no se pudo contar las páginas del PDF")
	ErrCVUploadLimit = errors.New("cv: se alcanzó el límite de subidas diarias")
	ErrCVReadFailed  = errors.New("cv: no se pudo leer el CV")
	ErrBYOKNoPDF     = errors.New("cv: la clave BYOK no soporta extracción de PDF")
)

// DownloadAttachment descarga el adjunto únicamente desde cdn.discordapp.com,
// impone el límite de tamaño y devuelve los bytes en memoria. Nunca escribe
// en disco. El contexto debe portar el timeout de descarga.
func DownloadAttachment(ctx context.Context, client *http.Client, attachmentURL string) ([]byte, error) {
	u, err := url.Parse(attachmentURL)
	if err != nil {
		return nil, fmt.Errorf("cv: URL del adjunto inválida: %w", err)
	}
	if u.Scheme != "https" || strings.ToLower(u.Host) != cdnHost {
		return nil, ErrNotCDN
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("cv: crear solicitud de descarga: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cv: descargar adjunto: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cv: descarga falló con status %d", resp.StatusCode)
	}

	// Leemos un byte extra para detectar exceso de tamaño sin almacenar más
	// del límite más uno en memoria.
	limited := io.LimitReader(resp.Body, maxPDFSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("cv: leer adjunto: %w", err)
	}
	if int64(len(data)) > maxPDFSize {
		return nil, ErrPDFLarge
	}
	return data, nil
}

// ValidatePDF verifica la firma %PDF-, el tamaño y cuenta las páginas (≤3).
// Devuelve los bytes y el número de páginas. No toca el disco.
func ValidatePDF(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, ErrInvalidPDF
	}
	if !bytes.HasPrefix(data, pdfSignature) {
		return 0, ErrInvalidPDF
	}
	pages, err := countPDFPages(data)
	if err != nil {
		return 0, err
	}
	if pages > maxPDFPages {
		return 0, ErrTooManyPages
	}
	if pages == 0 {
		return 0, ErrCannotCount
	}
	return pages, nil
}

// ---------------- Contador ligero de páginas PDF (sin dependencias) ----------

// pdfDict representa un diccionario PDF parsed como clave -> valor crudo.
type pdfDict map[string]string

func (d pdfDict) typeName() string {
	if d == nil {
		return ""
	}
	return pdfName(d["/Type"])
}

func (d pdfDict) refs(key string) []int {
	if d == nil {
		return nil
	}
	return parseRefs(d[key])
}

func pdfName(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "/") {
		value = value[1:]
	}
	return value
}

type objRef struct {
	num int
	gen int
}

// loadPDFObjects extrae los objetos del PDF (sin streams) indexados por número.
func loadPDFObjects(data []byte) (map[int]pdfDict, error) {
	objs := make(map[int]pdfDict)
	objRe := regexp.MustCompile(`(\d+)\s+(\d+)\s+obj\r?\n(.*?)\r?\nendobj`)
	matches := objRe.FindAllSubmatch(data, -1)
	for _, m := range matches {
		num, err := strconv.Atoi(string(m[1]))
		if err != nil {
			continue
		}
		content := m[3]
		dict, err := extractDict(content)
		if err != nil || dict == nil {
			continue
		}
		objs[num] = dict
	}
	return objs, nil
}

// extractDict parsea el primer diccionario << ... >> del contenido de un objeto.
func extractDict(content []byte) (pdfDict, error) {
	start := bytes.Index(content, []byte("<<"))
	if start < 0 {
		return nil, nil
	}
	rest := content[start:]
	end := bytes.Index(rest, []byte(">>"))
	if end < 0 {
		return nil, nil
	}
	dictBytes := rest[:end+2]
	tokens := tokenizeDict(dictBytes)
	return parseDictTokens(tokens)
}

// tokenizeDict divide un diccionario PDF en tokens respetando << >> [ ] y nombres.
func tokenizeDict(data []byte) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	i := 0
	n := len(data)
	for i < n {
		c := data[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			flush()
		case '<':
			if i+1 < n && data[i+1] == '<' {
				flush()
				tokens = append(tokens, "<<")
				i += 2
				continue
			}
			cur.WriteByte(c)
		case '>':
			if i+1 < n && data[i+1] == '>' {
				flush()
				tokens = append(tokens, ">>")
				i += 2
				continue
			}
			cur.WriteByte(c)
		case '[':
			flush()
			tokens = append(tokens, "[")
		case ']':
			flush()
			tokens = append(tokens, "]")
		case '/':
			flush()
			j := i + 1
			for j < n && isNameChar(data[j]) {
				j++
			}
			tokens = append(tokens, string(data[i:j]))
			i = j
			continue
		default:
			cur.WriteByte(c)
		}
		i++
	}
	flush()
	return tokens
}

func isNameChar(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '<', '>', '[', ']', '(', ')', '/', '%':
		return false
	}
	return true
}

// parseDictTokens convierte los tokens de un diccionario en mapa clave->valor.
// Lee exactamente un valor por clave: nombre ("/Catalog"), número,
// referencia indirecta ("2 0 R") o arreglo ("[ 3 0 R ]").
func parseDictTokens(tokens []string) (pdfDict, error) {
	d := make(pdfDict)
	i := 0
	if i < len(tokens) && tokens[i] == "<<" {
		i++
	}
	for i < len(tokens) && tokens[i] != ">>" {
		key := tokens[i]
		i++
		if i >= len(tokens) {
			break
		}
		if !strings.HasPrefix(key, "/") {
			// Valor sin clave previa: se ignora.
			continue
		}
		value := tokens[i]
		i++
		switch {
		case value == "[":
			// Arreglo hasta el corchete de cierre.
			parts := []string{"["}
			for i < len(tokens) && tokens[i] != "]" {
				parts = append(parts, tokens[i])
				i++
			}
			if i < len(tokens) {
				parts = append(parts, "]")
				i++
			}
			d[key] = strings.Join(parts, " ")
		case isNumber(value):
			// Posible referencia indirecta "N 0 R".
			if i+1 < len(tokens) && tokens[i] == "0" && tokens[i+1] == "R" {
				d[key] = value + " 0 R"
				i += 2
			} else {
				d[key] = value
			}
		default:
			// Nombre u otro valor de un solo token (p.ej. "/Catalog").
			d[key] = value
		}
	}
	return d, nil
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseRefs extrae las referencias indirectas "N 0 R" de un valor.
func parseRefs(value string) []int {
	var refs []int
	re := regexp.MustCompile(`(\d+)\s+0\s+R`)
	for _, m := range re.FindAllStringSubmatch(value, -1) {
		num, err := strconv.Atoi(m[1])
		if err == nil {
			refs = append(refs, num)
		}
	}
	return refs
}

// trailerRoot obtiene el número del objeto raíz (/Root) del tráiler.
func trailerRoot(objs map[int]pdfDict, data []byte) int {
	trailerStart := bytes.LastIndex(data, []byte("trailer"))
	if trailerStart < 0 {
		return 0
	}
	after := data[trailerStart:]
	dictStart := bytes.Index(after, []byte("<<"))
	if dictStart < 0 {
		return 0
	}
	dictEnd := bytes.Index(after[dictStart:], []byte(">>"))
	if dictEnd < 0 {
		return 0
	}
	dictBytes := after[dictStart : dictStart+dictEnd+2]
	d, err := parseDictTokens(tokenizeDict(dictBytes))
	if err != nil || d == nil {
		return 0
	}
	rootRefs := d.refs("/Root")
	if len(rootRefs) == 0 {
		return 0
	}
	return rootRefs[0]
}

// countPDFPages camina el árbol de páginas del PDF y devuelve el total.
func countPDFPages(data []byte) (int, error) {
	if !bytes.HasPrefix(data, pdfSignature) {
		return 0, ErrInvalidPDF
	}
	objs, err := loadPDFObjects(data)
	if err != nil {
		return 0, ErrCannotCount
	}
	if len(objs) == 0 {
		return 0, ErrCannotCount
	}
	root := trailerRoot(objs, data)
	if root == 0 {
		// Fallback: buscar el primer objeto de tipo Catalog.
		for num, d := range objs {
			if d.typeName() == "Catalog" {
				root = num
				break
			}
		}
		if root == 0 {
			return 0, ErrCannotCount
		}
	}
	pagesRefs := resolveRefs(objs, root, "/Pages")
	if len(pagesRefs) == 0 {
		return 0, ErrCannotCount
	}
	visited := make(map[int]bool)
	return walkPages(objs, pagesRefs[0], visited), nil
}

func resolveRefs(objs map[int]pdfDict, num int, key string) []int {
	d := objs[num]
	if d == nil {
		return nil
	}
	return d.refs(key)
}

func walkPages(objs map[int]pdfDict, num int, visited map[int]bool) int {
	if visited[num] {
		return 0
	}
	visited[num] = true
	d := objs[num]
	if d == nil {
		return 0
	}
	switch d.typeName() {
	case "Page":
		return 1
	case "Pages":
		total := 0
		for _, kid := range d.refs("/Kids") {
			total += walkPages(objs, kid, visited)
		}
		return total
	default:
		return 0
	}
}
