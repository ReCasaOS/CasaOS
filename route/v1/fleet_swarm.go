package v1

import (
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/labstack/echo/v4"
)

// The fleet's cluster (Docker swarm). On the master: its state, on and off, a
// box in or out, labels, managers. On a member: the owner's acceptance, given
// and withdrawn on the box itself, which the master cannot do in its place (no
// row of pkg/fleet/allow.go reaches these routes).

// GetFleetSwarm answers whether the cluster is on, each box's node or why it cannot join.
//
// @Summary fleet: the cluster and its nodes
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "this box is not a master"
// @Router /fleet/swarm [get]
func GetFleetSwarm(ctx echo.Context) error {
	v, err := fleet.Default.SwarmStatus()
	if err != nil {
		return swarmFail(ctx, err)
	}
	return ok(ctx, v)
}

// PutFleetSwarm turns the cluster on, on the fleet's private address or on the
// address given (one of this box's own), or off.
//
// @Summary fleet: turn the cluster on or off
// @Accept application/json
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "not a master, this box cannot run a cluster (data.reason), or forget while Docker answers"
// @Router /fleet/swarm [put]
func PutFleetSwarm(ctx echo.Context) error {
	var body struct {
		Enabled *bool  `json:"enabled"`
		Addr    string `json:"addr"`
		Forget  bool   `json:"forget"` // with enabled false: drop the record of a cluster whose Docker is gone
	}
	if err := ctx.Bind(&body); err != nil || body.Enabled == nil {
		return bad(ctx, errors.New("say enabled true or false"))
	}
	var err error
	switch {
	case *body.Enabled && body.Forget:
		return bad(ctx, errors.New("forget goes with enabled false"))
	case *body.Enabled:
		err = fleet.Default.EnableSwarm(body.Addr)
	default:
		err = fleet.Default.DisableSwarm(body.Forget)
	}
	if err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetSwarm(ctx)
}

// PostFleetSwarmNode makes a box a node of the cluster, once accepted on that box.
//
// @Summary fleet: a box joins the cluster
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "the box cannot join now (data.reason)"
// @Router /fleet/swarm/nodes/{id} [post]
func PostFleetSwarmNode(ctx echo.Context) error {
	if err := fleet.Default.SwarmJoin(ctx.Param("id")); err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetSwarm(ctx)
}

// DeleteFleetSwarmNode takes a box out of the cluster.
//
// @Summary fleet: a box leaves the cluster
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /fleet/swarm/nodes/{id} [delete]
func DeleteFleetSwarmNode(ctx echo.Context) error {
	if err := fleet.Default.SwarmRemove(ctx.Param("id")); err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetSwarm(ctx)
}

// PutFleetSwarmLabels replaces the owner's free labels of a box's node.
//
// @Summary fleet: a node's labels
// @Accept application/json
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /fleet/swarm/nodes/{id}/labels [put]
func PutFleetSwarmLabels(ctx echo.Context) error {
	var body struct {
		Labels map[string]string `json:"labels"`
	}
	if err := ctx.Bind(&body); err != nil {
		return bad(ctx, err)
	}
	if body.Labels == nil {
		body.Labels = map[string]string{}
	}
	if err := fleet.Default.SwarmLabels(ctx.Param("id"), body.Labels); err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetSwarm(ctx)
}

// PutFleetSwarmManagers sets the boxes that are managers beside the master: none or two.
//
// @Summary fleet: the cluster's managers
// @Accept application/json
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /fleet/swarm/managers [put]
func PutFleetSwarmManagers(ctx echo.Context) error {
	var body struct {
		Boxes []string `json:"boxes"`
	}
	if err := ctx.Bind(&body); err != nil {
		return bad(ctx, err)
	}
	if err := fleet.Default.SwarmManagers(body.Boxes); err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetSwarm(ctx)
}

// GetFleetMemberSwarm answers, on a member, whether the owner accepted the
// cluster on this box, and where its Docker stands.
//
// @Summary fleet: this box and the fleet's cluster
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /fleet/member/swarm [get]
func GetFleetMemberSwarm(ctx echo.Context) error {
	v, err := fleet.Default.MemberSwarmStatus()
	if err != nil {
		return swarmFail(ctx, err)
	}
	return ok(ctx, v)
}

// PutFleetMemberSwarm accepts, on this box, that its master makes it a node of
// the fleet's cluster. The page shows the warning first: the master can then
// do anything on this box. accept must be true.
//
// @Summary fleet: accept the cluster on this box
// @Accept application/json
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "this box follows no master, or cannot be a node (data.reason)"
// @Router /fleet/member/swarm [put]
func PutFleetMemberSwarm(ctx echo.Context) error {
	var body struct {
		Accept bool `json:"accept"`
	}
	if err := ctx.Bind(&body); err != nil || !body.Accept {
		return bad(ctx, errors.New("send accept true, after the warning"))
	}
	v, err := fleet.Default.AcceptSwarm()
	if err != nil {
		return swarmFail(ctx, err)
	}
	return ok(ctx, v)
}

// DeleteFleetMemberSwarm takes this box out of the fleet's cluster now and
// withdraws the acceptance; it needs no master. forget=true withdraws it when
// this box's Docker cannot be reached, without the leave.
//
// @Summary fleet: leave the cluster from this box
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Param forget query bool false "Docker is gone for good: withdraw without leaving"
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "forget while Docker answers"
// @Router /fleet/member/swarm [delete]
func DeleteFleetMemberSwarm(ctx echo.Context) error {
	if err := fleet.Default.LeaveSwarm(ctx.QueryParam("forget") == "true"); err != nil {
		return swarmFail(ctx, err)
	}
	return GetFleetMemberSwarm(ctx)
}

// swarmFail answers a cluster error with its status; a refusal carries its reason in data.
func swarmFail(ctx echo.Context, err error) error {
	var r *fleet.SwarmRefusal
	switch {
	case errors.As(err, &r):
		return ctx.JSON(http.StatusConflict, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error(), Data: map[string]string{"reason": r.Reason}})
	case errors.Is(err, fleet.ErrNoBox):
		return fail(ctx, http.StatusNotFound, err)
	case errors.Is(err, fleet.ErrMasterOff), errors.Is(err, fleet.ErrSwarmOff), errors.Is(err, fleet.ErrSwarmOn), errors.Is(err, fleet.ErrNotAMember), errors.Is(err, fleet.ErrDockerAnswers):
		return fail(ctx, http.StatusConflict, err)
	case errors.Is(err, fleet.ErrNoDocker), errors.Is(err, fleet.ErrDockerDown), errors.Is(err, fleet.ErrOffline):
		return fail(ctx, http.StatusServiceUnavailable, err)
	case errors.Is(err, fleet.ErrTimeout):
		return fail(ctx, http.StatusGatewayTimeout, err)
	}
	return bad(ctx, err)
}
