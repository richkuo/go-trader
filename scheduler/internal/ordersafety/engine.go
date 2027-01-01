package ordersafety

type Engine uint8

const (
	EngineUnset Engine = iota
	EnginePython
	EngineGo
)

func (e Engine) Fix(next Engine) Engine {
	if e != EngineUnset {
		return e
	}
	return next
}
