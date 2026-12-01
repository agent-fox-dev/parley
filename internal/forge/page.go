package forge

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/server"
)

// maxForgePage is the largest page a forge list reads, the largest GitHub
// and GitLab answer: a limit over it reads a page of this many.
const maxForgePage = 100

// Position is where a forge list continues: At is the position issuex
// returned for the next page, which carries what the list's first page
// found, such as the commit its check runs are read from, and Size is the
// page size it was returned for.
type Position struct {
	At   string `json:"at"`
	Size int    `json:"size"`
}

// Paging is the page of a forge list a request asks for. The forges page by
// number and size, so the page size is kept in the cursor: a request with a
// cursor reads the cursor's page with the cursor's size, since a size that
// changed between two pages would skip or repeat entries.
type Paging struct {
	// Position is the forge page to read: the first page of limit
	// entries, at most 100, or the cursor's.
	Position
	// Continued is true when the request carried a cursor.
	Continued bool

	page server.Page
}

// cursorRefused is the refusal of a cursor the route cannot continue.
func cursorRefused() error {
	return server.InvalidRequest("cursor is malformed or belongs to another query")
}

// ReadPaging reads the limit and the cursor of a forge list request, as
// server.ReadPage does (a limit from 1 to 200, by default 50, and a cursor
// issued for the same route, path parameters and query parameters other
// than cursor and limit). A cursor must carry a forge position and a page
// size from 1 to 100, and a limit given with it must read a page of that
// size: equal it, or exceed 100 when it is 100, so that a client that
// repeats its limit with every cursor reads on. A refusal is 400
// invalid_request.
func ReadPaging(r *http.Request) (Paging, error) {
	page, err := server.ReadPage(r)
	if err != nil {
		return Paging{}, err
	}
	p := Paging{Position: Position{Size: min(page.Limit, maxForgePage)}, page: page}
	var pos Position
	continued, err := page.After(&pos)
	if err != nil || !continued {
		return p, err
	}
	if pos.At == "" || pos.Size < 1 || pos.Size > maxForgePage {
		return Paging{}, cursorRefused()
	}
	if r.URL.Query().Has("limit") && min(page.Limit, maxForgePage) != pos.Size {
		return Paging{}, server.InvalidRequest(fmt.Sprintf("limit must be left out or equal the cursor's page size, %d", pos.Size))
	}
	p.Position, p.Continued = pos, true
	return p, nil
}

// forgePage is the page p asks issuex for.
func (p Paging) forgePage() issuex.Page { return issuex.Page{Size: p.Size, Position: p.At} }

// next is the position that continues p's list at the issuex position at,
// nil when at is "", the last page.
func (p Paging) next(at string) *Position {
	if at == "" {
		return nil
	}
	return &Position{At: at, Size: p.Size}
}

// WriteList answers the page p of a forge list: items, never null, and a
// next_cursor that continues at next, null when next is nil, followed by
// members.
func WriteList[T any](w http.ResponseWriter, p Paging, items []T, next *Position, members ...server.Member) error {
	var cursor *string
	if next != nil {
		c, err := p.page.Cursor(next)
		if err != nil {
			return err
		}
		cursor = &c
	}
	return server.WriteList(w, items, cursor, members...)
}

// serveList answers the page p of a forge list that read reads from
// issuex, each item as the hub answers it. issuex refuses, before it sends
// anything, a position that is not one it returned for this list, which a
// cursor carries: that is the caller's cursor, refused like any other the
// route cannot read.
func serveList[T, U any](w http.ResponseWriter, p Paging, read func(issuex.Page) (issuex.List[T], error), item func(T) U) error {
	l, err := read(p.forgePage())
	if p.Continued && errors.Is(err, issuex.ErrInvalidRequest) {
		return cursorRefused()
	}
	if err != nil {
		return err
	}
	return WriteList(w, p, mapItems(l.Items, item), p.next(l.Next))
}

// mapItems is items, each as item maps it, never nil.
func mapItems[T, U any](items []T, item func(T) U) []U {
	out := make([]U, 0, len(items))
	for _, i := range items {
		out = append(out, item(i))
	}
	return out
}
