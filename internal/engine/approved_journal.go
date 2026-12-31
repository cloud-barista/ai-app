package engine

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"

	"github.com/ish-hcc/ai-agent-proto/internal/archive"
)

// journalKey is how a record of an approval journal starts, and how the
// request inside it does.
var journalKey = regexp.MustCompile(`"correlationId":"([^"\\]+)","revision":([0-9]+)[,}]`)

// checkJournal refuses to go by the newest record found of flow when a damaged
// line after it may hold a newer one: what was applied would be applied again
// under new deployment IDs. revision is that of the record found, or 0 when
// there was none. A damaged record of that same revision is no danger, since
// the deployment IDs reserved for it are in the record found.
func checkJournal(path, flow string, revision int, damaged []archive.Damaged) error {
	for _, d := range damaged {
		keys := journalKey.FindAllSubmatchIndex(d.Text, -1)
		// Every record in the line has to be known: one cut short may have the
		// next one behind it.
		known := len(keys) > 0 && keys[0][0] == 1 && len(keys) == bytes.Count(d.Text, []byte(`"correlationId`))
		mine := false
		for _, k := range keys {
			n, err := strconv.Atoi(string(d.Text[k[4]:k[5]]))
			if string(d.Text[k[2]:k[3]]) == flow && (err != nil || n != revision) {
				mine = true
			}
		}
		if mine || !known {
			return fmt.Errorf("line %d of the approval journal %s is damaged and may hold a newer state of this flow: "+
				"compare the deployments of the node with the journal, then remove the line and send the request again", d.Line, path)
		}
	}
	return nil
}
