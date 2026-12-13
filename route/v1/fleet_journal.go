package v1

import (
	"errors"
	"strconv"

	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/labstack/echo/v4"
)

// The journal's page: journalLimit lines unless the dashboard asks for fewer, maxJournalLimit at most.
const journalLimit, maxJournalLimit = 50, 200

// GetFleetJournal answers the master's journal, newest first: the lines before
// the id `before`, of the box `box` when given, `limit` at most, and whether
// there are more.
//
// @Summary fleet: what happened to the boxes and what was launched on them
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Param before query int false "only the lines older than this id"
// @Param limit query int false "how many lines, 50 by default, 200 at most"
// @Param box query string false "only the lines of this box"
// @Success 200 {object} model.Result
// @Failure 400 {object} model.Result "before or limit is not a number in range"
// @Failure 409 {object} model.Result "this box is not a master"
// @Router /fleet/journal [get]
func GetFleetJournal(ctx echo.Context) error {
	before, limit := int64(0), journalLimit
	if s := ctx.QueryParam("before"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 1 {
			return bad(ctx, errors.New("before must be a line id"))
		}
		before = n
	}
	if s := ctx.QueryParam("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxJournalLimit {
			return bad(ctx, errors.New("limit must be between 1 and 200"))
		}
		limit = n
	}
	entries, more, on := fleet.Default.Journal(before, limit, ctx.QueryParam("box"))
	if !on {
		return boxResult(ctx, fleet.ErrMasterOff)
	}
	return ok(ctx, map[string]any{"entries": entries, "more": more})
}
