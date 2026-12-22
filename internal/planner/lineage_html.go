package planner

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

//go:embed assets/lineage.html
var lineageHTMLTemplate string

// WriteLineageHTML writes a self-contained, offline interactive HTML webpage
// displaying the field-level lineage graph. The JSON graph is embedded directly
// inside a <script type="application/json"> tag so the file opens over file://
// with zero network requests and zero server process.
func WriteLineageHTML(w io.Writer, g *LineageGraph) error {
	raw, err := json.Marshal(g)
	if err != nil {
		return fmt.Errorf("marshaling lineage graph: %w", err)
	}
	// Prevent premature </script> closing inside embedded JSON.
	safeJSON := strings.ReplaceAll(string(raw), "</", `<\/`)
	out := strings.Replace(lineageHTMLTemplate, "__LINEAGE_JSON__", safeJSON, 1)
	_, err = io.WriteString(w, out)
	return err
}
