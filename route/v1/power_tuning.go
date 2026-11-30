package v1

import (
	"errors"
	"net/http"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/powertune"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// PowerTuner holds the power savings a person turned on (CasaOS#221); a var for the tests.
var PowerTuner = powertune.New("/var/lib/casaos/power-tuning.json")

// ApplyPowerTuning writes the choices again at the start of the box: the kernel forgets them at each boot. A minute after
// the start, once slow disks have answered on their ports: a port still being probed would look unused.
func ApplyPowerTuning() {
	// a reading a minute of what the machine does, from the start
	go func() {
		for now := range time.Tick(time.Minute) {
			PowerTuner.Sample(now)
		}
	}()
	PowerTuner.Sample(time.Now())
	time.Sleep(time.Minute)
	for _, err := range PowerTuner.Apply() {
		logger.Error("a power setting could not be written again", zap.Error(err))
	}
}

// GetPowerTuning lists the power savings this machine offers and how each stands.
func GetPowerTuning(ctx echo.Context) error {
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: PowerTuner.Status()})
}

// PutPowerTuning turns one saving on or takes it back: {"id": "pci:0000:00:14.0", "on": true}, or sets the processor's
// preference: {"preference": "balance_power"} ("" takes it back), or turns on everything offered: {"all": true}.
// The processor's governor and turbo go the same way: {"governor": "powersave"}, {"turbo": "off"} ("" takes each back).
func PutPowerTuning(ctx echo.Context) error {
	var body struct {
		ID         string  `json:"id"`
		On         bool    `json:"on"`
		Preference *string `json:"preference"`
		All        bool    `json:"all"`
		Governor   *string `json:"governor"`
		Turbo      *string `json:"turbo"`
	}
	if err := ctx.Bind(&body); err != nil {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error()})
	}
	// one thing at a time: a body that asks for two is refused rather than half done
	asked := 0
	for _, given := range []bool{body.ID != "", body.All, body.Preference != nil, body.Governor != nil, body.Turbo != nil} {
		if given {
			asked++
		}
	}
	var err error
	switch {
	case asked != 1:
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: "give one of: an id with on, a preference, a governor, a turbo, or all"})
	case body.Governor != nil:
		err = PowerTuner.SetGovernor(*body.Governor)
	case body.Turbo != nil:
		err = PowerTuner.SetTurbo(*body.Turbo)
	case body.All:
		err = PowerTuner.SetAll()
	case body.Preference != nil:
		err = PowerTuner.SetPreference(*body.Preference)
	default:
		err = PowerTuner.Set(body.ID, body.On)
	}
	if err != nil {
		return powerTuningError(ctx, err)
	}
	return GetPowerTuning(ctx)
}

// DeletePowerTuning takes every choice back.
func DeletePowerTuning(ctx echo.Context) error {
	if err := PowerTuner.Restore(); err != nil {
		return powerTuningError(ctx, err)
	}
	return GetPowerTuning(ctx)
}

func powerTuningError(ctx echo.Context, err error) error {
	if errors.Is(err, powertune.ErrUnknown) || errors.Is(err, powertune.ErrPreference) || errors.Is(err, powertune.ErrGovernor) || errors.Is(err, powertune.ErrTurbo) {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error()})
	}
	return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
}
