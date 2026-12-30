package hlsign

import (
	"errors"
	"fmt"
	"regexp"
)

const (
	TifAlo = "Alo"
	TifGtc = "Gtc"
	TifIoc = "Ioc"
)

var cloidPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{32}$`)

type Action interface {
	Type() string
	wire() (object, error)
}

type Trigger struct {
	Px       float64
	IsMarket bool
	Tpsl     string
}

type Order struct {
	Asset      int
	IsBuy      bool
	Px         float64
	Size       float64
	ReduceOnly bool
	Tif        string
	Trigger    *Trigger
	Cloid      string
}

type Modify struct {
	OID   int64
	Order Order
}

type Cancel struct {
	Asset int
	OID   int64
}

type CancelByCloid struct {
	Asset int
	Cloid string
}

type UpdateLeverage struct {
	Asset    int
	IsCross  bool
	Leverage int
}

func (Order) Type() string          { return "order" }
func (Modify) Type() string         { return "batchModify" }
func (Cancel) Type() string         { return "cancel" }
func (CancelByCloid) Type() string  { return "cancelByCloid" }
func (UpdateLeverage) Type() string { return "updateLeverage" }

func assetWire(asset int) (uint64, error) {
	if asset < 0 {
		return 0, fmt.Errorf("the asset index %d is negative", asset)
	}
	return uint64(asset), nil
}

func positiveDecimal(x float64, label string) (string, error) {
	text, err := WireDecimal(x)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if !(x > 0) || text == "0" {
		return "", fmt.Errorf("the %s %v is not positive", label, x)
	}
	return text, nil
}

func (o Order) orderWire() (object, error) {
	asset, err := assetWire(o.Asset)
	if err != nil {
		return nil, err
	}
	px, err := positiveDecimal(o.Px, "order price")
	if err != nil {
		return nil, err
	}
	size, err := positiveDecimal(o.Size, "order size")
	if err != nil {
		return nil, err
	}
	var kind object
	switch {
	case o.Trigger != nil && o.Tif != "":
		return nil, errors.New("an order is a limit or a trigger, never both")
	case o.Trigger != nil:
		if o.Trigger.Tpsl != "sl" && o.Trigger.Tpsl != "tp" {
			return nil, fmt.Errorf("the trigger kind %q is not sl or tp", o.Trigger.Tpsl)
		}
		trigger, terr := positiveDecimal(o.Trigger.Px, "trigger price")
		if terr != nil {
			return nil, terr
		}
		kind = object{{"trigger", object{{"isMarket", o.Trigger.IsMarket}, {"triggerPx", trigger}, {"tpsl", o.Trigger.Tpsl}}}}
	case o.Tif == TifAlo || o.Tif == TifGtc || o.Tif == TifIoc:
		kind = object{{"limit", object{{"tif", o.Tif}}}}
	default:
		return nil, fmt.Errorf("the time in force %q is not Alo, Gtc or Ioc", o.Tif)
	}
	out := object{{"a", asset}, {"b", o.IsBuy}, {"p", px}, {"s", size}, {"r", o.ReduceOnly}, {"t", kind}}
	if o.Cloid != "" {
		if !cloidPattern.MatchString(o.Cloid) {
			return nil, fmt.Errorf("the client order id %q is not a 16-byte hex value", o.Cloid)
		}
		out = append(out, field{"c", o.Cloid})
	}
	return out, nil
}

func (o Order) wire() (object, error) {
	order, err := o.orderWire()
	if err != nil {
		return nil, err
	}
	return object{{"type", o.Type()}, {"orders", array{order}}, {"grouping", "na"}}, nil
}

func (m Modify) wire() (object, error) {
	if m.OID <= 0 {
		return nil, fmt.Errorf("the order id %d is not positive", m.OID)
	}
	order, err := m.Order.orderWire()
	if err != nil {
		return nil, err
	}
	return object{{"type", m.Type()}, {"modifies", array{object{{"oid", uint64(m.OID)}, {"order", order}}}}}, nil
}

func (c Cancel) wire() (object, error) {
	asset, err := assetWire(c.Asset)
	if err != nil {
		return nil, err
	}
	if c.OID <= 0 {
		return nil, fmt.Errorf("the order id %d is not positive", c.OID)
	}
	return object{{"type", c.Type()}, {"cancels", array{object{{"a", asset}, {"o", uint64(c.OID)}}}}}, nil
}

func (c CancelByCloid) wire() (object, error) {
	asset, err := assetWire(c.Asset)
	if err != nil {
		return nil, err
	}
	if !cloidPattern.MatchString(c.Cloid) {
		return nil, fmt.Errorf("the client order id %q is not a 16-byte hex value", c.Cloid)
	}
	return object{{"type", c.Type()}, {"cancels", array{object{{"asset", asset}, {"cloid", c.Cloid}}}}}, nil
}

func (u UpdateLeverage) wire() (object, error) {
	asset, err := assetWire(u.Asset)
	if err != nil {
		return nil, err
	}
	if u.Leverage < 1 {
		return nil, fmt.Errorf("the leverage %d is below 1", u.Leverage)
	}
	return object{{"type", u.Type()}, {"asset", asset}, {"isCross", u.IsCross}, {"leverage", uint64(u.Leverage)}}, nil
}
