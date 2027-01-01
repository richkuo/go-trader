package ordersafety

type State uint8

const (
	StateUnreadable State = iota
	Submitting
	Waiting
	Settling
	Final
)

func (s State) Unresolved() bool { return s != Final }

func (r Rules) May(from, to State) bool {
	switch {
	case from == StateUnreadable || from >= Final || to > Final:
		return false
	case from == to:
		return from != Settling || r.SettlesAgain
	}
	return from < to
}
