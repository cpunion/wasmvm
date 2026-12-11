package component

import (
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/internal/component/validate"
)

func (in *Instance) matchValue(a, b *model.Type, left, right *namespace) (bool, error) {
	plan := in.comparisons.Get(a, b, in.config.Validate.MaxNodes)
	if plan == nil {
		return in.matchValueUncached(a, b, left, right)
	}
	if !plan.HasResources() {
		return plan.Outcome()
	}
	for _, pair := range plan.Nominals() {
		l, r := left.resources[pair.Left], right.resources[pair.Right]
		if l == nil || r == nil || l.identity != r.identity {
			return false, nil
		}
	}
	return plan.Outcome()
}

func (in *Instance) matchValueUncached(a, b *model.Type, left, right *namespace) (bool, error) {
	return validate.EqualValue(a, b, in.config.Validate.MaxNodes, func(a, b uint64) bool {
		l, r := left.resources[a], right.resources[b]
		return l != nil && r != nil && l.identity == r.identity
	})
}
