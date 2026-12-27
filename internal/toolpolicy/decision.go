package toolpolicy

// Decision values are ordered by precedence. A missing decision is invalid.
type Decision uint8

const (
	Allow Decision = iota + 1
	Error
	Ask
	Deny
)

func (d Decision) CanExecute() bool { return d == Allow }

// Evaluator is an injectable local policy. Implementations must be pure.
type Evaluator interface {
	Evaluate(Operation) Decision
}

// Resolve combines already evaluated rules without invoking any services.
// A sensitive unknown requires review even if every rule allows it.
func Resolve(op Operation, decisions ...Decision) Decision {
	result := Allow
	if len(decisions) == 0 || op.arguments == "" {
		result = Error
	}
	if e := op.scope.Effects; e.Unknown && e.Sensitive {
		result = Ask
	}
	for _, d := range decisions {
		if d < Allow || d > Deny {
			d = Error
		}
		result = max(result, d)
	}
	return result
}

// Rules composes local evaluators against the same snapshot.
type Rules []Evaluator

func (rules Rules) Evaluate(op Operation) Decision {
	votes := make([]Decision, len(rules))
	for i, rule := range rules {
		if rule != nil {
			votes[i] = rule.Evaluate(op)
		}
	}
	return Resolve(op, votes...)
}
