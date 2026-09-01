package report

import (
	"encoding/json"
	"io"

	"github.com/sibikrish3000/dcd/internal/model"
)

// JSON writes the machine-readable report.
//
// It is deliberately the thinnest renderer in the package: the whole point of
// `model.Report` being the output contract is that `--json` needs no rendering
// decisions at all. Anything this function had to compute would be a fact the
// terminal renderer either duplicates or contradicts, and the JSON consumer
// would be the one to find out — theirs is the number nobody eyeballs.
//
// Indented on purpose. The output ends up in CI logs and in `jq` pipelines, and
// a diffable payload is worth the bytes.
func JSON(w io.Writer, rep model.Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// Report is a fixed struct of plain data, so HTML escaping only mangles
	// instruction text containing &, < or > — all legal in a RUN line.
	enc.SetEscapeHTML(false)
	return enc.Encode(normalized(rep))
}

// normalized replaces nil slices with empty ones.
//
// `"findings": null` and `"findings": []` are the same thing to a Go decoder
// and very much not the same thing to `jq '.findings | length'` or to a
// TypeScript consumer that iterates without a guard. A schema that promises an
// array should always produce one.
func normalized(rep model.Report) model.Report {
	if rep.Findings == nil {
		rep.Findings = []model.Finding{}
	}
	if rep.Steps == nil {
		rep.Steps = []model.Step{}
	}
	if rep.Env.Bases == nil {
		rep.Env.Bases = []model.BaseView{}
	}
	for i := range rep.Findings {
		if rep.Findings[i].Impact.Steps == nil {
			rep.Findings[i].Impact.Steps = []int{}
		}
	}
	return rep
}
