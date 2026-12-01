package forge

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/server"
)

// labelsAdd is the number of the issue labels are added to, and their
// names.
type labelsAdd struct {
	number int64
	names  []string
}

// readLabelsAdd reads the number and the body of a label addition: a bare
// JSON array of 1 to maxNames names, none blank.
func readLabelsAdd(r *http.Request, call *Call) error {
	n, err := PathNumber(r)
	if err != nil {
		return err
	}
	var raw []byte
	if r.Body != nil {
		if raw, err = io.ReadAll(r.Body); err != nil {
			return server.InvalidRequest("the body cannot be read")
		}
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return server.InvalidRequest("the body must be a JSON array of label names")
	}
	names, err := readNames("labels", raw)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return server.InvalidRequest("labels must hold at least one name")
	}
	call.Params = labelsAdd{number: n, names: names}
	return nil
}

// addLabels adds the names to the issue and leaves the labels it carries in
// place; the answer has no body. Its event has the number and the names as
// labels.
func addLabels(ctx context.Context, call *Call) (written, error) {
	in := call.Params.(labelsAdd)
	ev := writeEvent{number: in.number, extra: map[string]any{"labels": in.names}}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	if err := client.AddLabels(ctx, call.ref(in.number, false), in.names); err != nil {
		return written{event: ev}, err
	}
	return written{status: http.StatusNoContent, event: ev}, nil
}

// labelRemove is the number of the issue a label is removed from, and the
// label's name.
type labelRemove struct {
	number int64
	name   string
}

// readLabelRemove reads the number and the label name of a removal: the
// last path segment, which the router has decoded once, so that type%2Fbug
// names type/bug. A blank name is refused.
func readLabelRemove(r *http.Request, call *Call) error {
	n, err := PathNumber(r)
	if err != nil {
		return err
	}
	name := server.Param(r, "name")
	if blank(name) {
		return server.InvalidRequest("the label name must not be blank")
	}
	call.Params = labelRemove{number: n, name: name}
	return nil
}

// removeLabel removes the label from the issue; an issue that does not
// carry it is left as it is, and the answer is the same, with no body; an
// issue the forge does not hold is its 404. The name is sent as one path
// segment where the forge takes it in the path, a name of dots escaped, so
// that it names the label and not the issue. Its event has the number and
// the name as label.
func removeLabel(ctx context.Context, call *Call) (written, error) {
	in := call.Params.(labelRemove)
	ev := writeEvent{number: in.number, extra: map[string]any{"label": in.name}}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	if err := client.RemoveLabel(ctx, call.ref(in.number, false), in.name); err != nil {
		return written{event: ev}, err
	}
	return written{status: http.StatusNoContent, event: ev}, nil
}

// defaultLabelColor is the colour of a label created without one.
const defaultLabelColor = "ededed"

// labelEnsure is the label an ensure creates when the forge does not hold
// it: its name, its colour in lower case without #, and its description,
// "" for none.
type labelEnsure struct {
	name, color, description string
}

// readLabelEnsure reads the body of a label ensure: a name, required and
// not blank; a colour, six hex digits in either case with or without a
// leading #; a description, a string.
func readLabelEnsure(r *http.Request, call *Call) error {
	m, err := readObject(r)
	if err != nil {
		return err
	}
	var name, color, description *string
	if err := cmp.Or(m.required("name", &name), m.text("color", &color), m.text("description", &description)); err != nil {
		return err
	}
	in := labelEnsure{name: *name, color: defaultLabelColor, description: valueOf(description)}
	if color != nil {
		c, ok := labelColor(*color)
		if !ok {
			return server.InvalidRequest("color must be six hex digits, with or without a leading #")
		}
		in.color = c
	}
	call.Params = in
	return nil
}

// labelColor is c in lower case without its leading #, and false when it
// is not six hex digits.
func labelColor(c string) (string, bool) {
	c = strings.ToLower(strings.TrimPrefix(c, "#"))
	if len(c) != 6 || strings.Trim(c, "0123456789abcdef") != "" {
		return "", false
	}
	return c, true
}

// ensureLabel answers the label of the name the request gives as the forge
// holds it, unchanged, or creates it when the forge holds none. A label
// another caller created between the lookup and the create is read again
// and answered as found. The answer is 201 when this call created the
// label, else 200. Its event has the name as label and whether this call
// created it.
func ensureLabel(ctx context.Context, call *Call) (written, error) {
	in := call.Params.(labelEnsure)
	ev := writeEvent{id: in.name, extra: map[string]any{"label": in.name, "created": false}}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	held, existed, err := client.EnsureLabel(ctx, call.Repo(), issuex.Label{Name: in.name, Color: in.color, Description: in.description})
	if err != nil {
		return written{event: ev}, err
	}
	if existed {
		return written{status: http.StatusOK, body: labelOf(held), event: ev}, nil
	}
	ev.extra["created"] = true
	return written{status: http.StatusCreated, body: labelOf(held), event: ev}, nil
}
