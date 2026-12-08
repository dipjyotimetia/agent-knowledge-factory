package sharepoint

import (
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/textextract"
)

// ExtractHTML renders page HTML as text. script and style contents are
// dropped. The result is capped at limit bytes.
func ExtractHTML(raw string, limit int) (string, error) {
	text, err := textextract.HTML(raw, limit)
	return text, rejected(err)
}

// ExtractDocx reads paragraph text from a docx zip. It refuses a zip with
// too many entries, a path that escapes, or an uncompressed size above limit.
func ExtractDocx(raw []byte, limit int) (string, error) {
	text, err := textextract.Docx(raw, limit)
	return text, rejected(err)
}

// ExtractPDF pulls literal text from a small PDF. A file with script, launch,
// embedded-file or encryption markers is refused. Flate streams are inflated
// only up to limit bytes.
func ExtractPDF(raw []byte, limit int) (string, error) {
	text, err := textextract.PDF(raw, limit)
	return text, rejected(err)
}

// rejected maps a shared extractor refusal onto the connector contract's
// ErrContentRejected, keeping the same fixed reason text.
func rejected(err error) error {
	if re, ok := errors.AsType[*textextract.RejectedError](err); ok {
		return fmt.Errorf("%w: %s", ingestion.ErrContentRejected, re.Reason)
	}
	return err
}
