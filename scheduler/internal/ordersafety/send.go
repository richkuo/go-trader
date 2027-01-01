package ordersafety

type Send uint8

const (
	SendUnknown Send = iota
	NotSent
	Refused
	Answered
)

func TransportFailure(connected bool) Send {
	if connected {
		return SendUnknown
	}
	return NotSent
}

type Evidence uint8

const (
	Unproven Evidence = iota
	Absent
	Working
	Filled
)

type Action uint8

const (
	Hold Action = iota
	NoFill
	Track
	Settle
)

func Conclude(send Send, evidence Evidence) Action {
	unaccepted := send == NotSent || send == Refused
	switch evidence {
	case Unproven:
		if unaccepted {
			return NoFill
		}
	case Absent:
		return NoFill
	case Working:
		if !unaccepted {
			return Track
		}
	case Filled:
		if !unaccepted {
			return Settle
		}
	}
	return Hold
}
