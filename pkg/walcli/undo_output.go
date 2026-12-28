package walcli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/argon-lab/argon/v2/internal/undo"
)

// WriteUndoPlanItems writes one line for each document an undo reverts or
// skips. A limit above 0 cuts each of the three lists there and says how many
// more there are.
func WriteUndoPlanItems(w io.Writer, plan *UndoPlan, limit int) {
	list := func(total int, more string, write func(i int)) {
		shown := total
		if limit > 0 {
			shown = min(total, limit)
		}
		for i := range shown {
			write(i)
		}
		if shown < total {
			_, _ = fmt.Fprintf(w, "  … and %d more %s\n", total-shown, more)
		}
	}
	list(len(plan.Compensations), "to revert", func(i int) {
		c := plan.Compensations[i]
		action := "restore"
		if c.Restore == nil {
			action = "delete "
		}
		_, _ = fmt.Fprintf(w, "  %s %s/%s\n", action, c.Collection, FormatDocumentID(c.DocumentID))
	})
	list(len(plan.Conflicts), "conflict(s)", func(i int) {
		c := plan.Conflicts[i]
		_, _ = fmt.Fprintf(w, "  CONFLICT %s/%s: modified by %q at LSN %d — skipped\n",
			c.Collection, FormatDocumentID(c.DocumentID), c.OtherActor, c.AtLSN)
	})
	docs := plan.UnrecoverableDocuments()
	list(len(plan.Unrecoverable), "unrecoverable", func(i int) {
		name := plan.Unrecoverable[i]
		if len(docs) == len(plan.Unrecoverable) {
			name = docs[i][0] + "/" + FormatDocumentID(docs[i][1])
		}
		_, _ = fmt.Fprintf(w, "  UNRECOVERABLE %s: no pre-image available — skipped\n", name)
	})
}

// RESTUndoPlan is the plan of a dry run as the REST API returns it: the shape
// of the CLI's JSON output, with empty lists instead of null.
func RESTUndoPlan(plan *UndoPlan, canonical bool) (any, error) {
	view := *plan
	view.Compensations = append([]undo.Compensation{}, plan.Compensations...)
	view.Conflicts = append([]undo.Conflict{}, plan.Conflicts...)
	view.Unrecoverable = append([]string{}, plan.Unrecoverable...)
	if canonical {
		return ExtendedUndoPlan(&view)
	}
	for i := range view.Compensations {
		c := &view.Compensations[i]
		c.ID, c.Restore, c.Before = restBSONValue(c.ID), restDocument(c.Restore), restDocument(c.Before)
	}
	return &view, nil
}

// ExtendedUndoPlan shows the documents of a plan as canonical Extended JSON.
func ExtendedUndoPlan(plan *UndoPlan) (any, error) {
	type compensation struct {
		Collection         string          `json:"collection"`
		DocumentID         string          `json:"document_id"`
		ID                 json.RawMessage `json:"id"`
		Restore            json.RawMessage `json:"restore"`
		Before             json.RawMessage `json:"before"`
		LiteralDollarPaths []string        `json:"literal_dollar_paths,omitempty"`
	}
	view := struct {
		*UndoPlan
		Compensations []compensation `json:"compensations"`
	}{UndoPlan: plan}
	if plan.Compensations != nil {
		view.Compensations = make([]compensation, 0, len(plan.Compensations))
	}
	for _, c := range plan.Compensations {
		// Encode one wrapper so the typed ID and any nested images follow
		// the same encoding rules. Nil images represent absent documents.
		raw, paths, err := CanonicalDocumentJSON(map[string]any{"id": c.ID, "restore": c.Restore, "before": c.Before})
		if err != nil {
			return nil, fmt.Errorf("compensation for %s/%s: %w", c.Collection, c.DocumentID, err)
		}
		item := compensation{Collection: c.Collection, DocumentID: c.DocumentID}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if c.Restore == nil {
			item.Restore = json.RawMessage("null")
		}
		if c.Before == nil {
			item.Before = json.RawMessage("null")
		}
		item.LiteralDollarPaths = paths
		view.Compensations = append(view.Compensations, item)
	}
	return view, nil
}
