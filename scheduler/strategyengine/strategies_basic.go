package strategyengine

func init() {
	registerOpen("hold", openStrategy{run: func(f *Frame, _ Params) *Result { return newResult(f.Len()) }})
}
