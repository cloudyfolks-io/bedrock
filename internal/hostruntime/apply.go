package hostruntime

import (
	"context"
	"errors"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

var errSkipped = errors.New("skipped")

func steps() []step {
	return []step{
		{name: "modules", run: modulesStep},
		{name: "sysctls", run: sysctlsStep},
		{name: "tenantLegs", run: legsStep},
		{name: "containerdMirrors", run: mirrorsStep},
		{name: "containerdDevices", run: devicesStep},
		{name: "containerdAppArmor", run: appArmorStep},
		{name: "lvmFilter", run: lvmFilterStep},
	}
}

func Apply(ctx context.Context, deps Deps, config Config) []v1alpha1.StepResult {
	all := steps()
	results := make([]v1alpha1.StepResult, 0, len(all))
	for _, s := range all {
		message, err := s.run(ctx, deps, config)
		results = append(results, result(s.name, message, err))
	}
	return results
}

func result(name, message string, err error) v1alpha1.StepResult {
	switch {
	case errors.Is(err, errSkipped):
		return v1alpha1.StepResult{Name: name, State: StateSkipped, Message: message}
	case err != nil:
		return v1alpha1.StepResult{Name: name, State: StateFailed, Message: err.Error()}
	default:
		return v1alpha1.StepResult{Name: name, State: StateApplied, Message: message}
	}
}

func Failed(steps []v1alpha1.StepResult) bool {
	for _, s := range steps {
		if s.State == StateFailed {
			return true
		}
	}
	return false
}
