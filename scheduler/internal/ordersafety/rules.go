package ordersafety

type Operation uint8

const (
	Entry Operation = iota
	CrossClose
	ReduceClose
)

type Prior uint8

const (
	PriorUnreadable Prior = iota
	PriorClear
	PriorUnresolved
)

type Admission uint8

const (
	Refuse Admission = iota
	ProveFirst
	Proceed
)

type Rules struct {
	SendsBeforeConnection   int
	SendsAfterProvenRefusal int
	CloseProvesPrior        bool
	ReduceWithoutRecord     bool
	SettlesAgain            bool
}

func (r Rules) SendAgain(last Send, provenUnprocessed bool, sends int) bool {
	switch last {
	case NotSent:
		return sends < r.SendsBeforeConnection
	case Refused:
		return provenUnprocessed && sends < r.SendsAfterProvenRefusal
	}
	return false
}

func (r Rules) Admit(operation Operation, prior Prior) Admission {
	proves := r.CloseProvesPrior && (operation == CrossClose || operation == ReduceClose)
	switch {
	case prior == PriorClear, proves && prior == PriorUnreadable:
		return Proceed
	case proves && prior == PriorUnresolved:
		return ProveFirst
	}
	return Refuse
}

func (r Rules) WithoutRecord(operation Operation) bool {
	return r.ReduceWithoutRecord && operation == ReduceClose
}
