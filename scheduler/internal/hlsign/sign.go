package hlsign

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const redacted = "[redacted]"

var errKey = errors.New("the signing key is not a valid private key")

type Key struct {
	priv    *secp256k1.PrivateKey
	address string
}

func ParseKey(text string) (*Key, error) {
	text = strings.TrimSpace(text)
	if len(text) >= 2 && (text[:2] == "0x" || text[:2] == "0X") {
		text = text[2:]
	}
	if len(text) == 63 {
		text = "0" + text
	}
	if len(text) != 64 {
		return nil, errKey
	}
	raw, err := hex.DecodeString(text)
	if err != nil {
		return nil, errKey
	}
	defer clear(raw)
	var scalar secp256k1.ModNScalar
	if overflow := scalar.SetByteSlice(raw); overflow || scalar.IsZero() {
		scalar.Zero()
		return nil, errKey
	}
	priv := secp256k1.NewPrivateKey(&scalar)
	scalar.Zero()
	return &Key{priv: priv, address: PublicAddress(priv.PubKey())}, nil
}

func (k *Key) Clear() {
	if k != nil && k.priv != nil {
		k.priv.Zero()
		k.priv = nil
	}
}

func (k *Key) Address() string { return k.address }

func (k Key) String() string { return redacted }

func (k Key) GoString() string { return redacted }

func (k Key) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, redacted) }

func (k Key) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

func keccak(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func PublicAddress(pub *secp256k1.PublicKey) string {
	lower := hex.EncodeToString(keccak(pub.SerializeUncompressed()[1:])[12:])
	sum := keccak([]byte(lower))
	out := []byte(lower)
	for i, c := range out {
		nibble := sum[i/2] >> 4
		if i%2 == 1 {
			nibble = sum[i/2] & 0x0f
		}
		if c >= 'a' && nibble >= 8 {
			out[i] = c - 'a' + 'A'
		}
	}
	return "0x" + string(out)
}

type Request struct {
	Action         Action
	Nonce          uint64
	ExpiresAfterMs int64
	Mainnet        bool
}

type Signed struct {
	Body       []byte
	ActionHash [32]byte
	Digest     [32]byte
}

func ActionHash(r Request) ([32]byte, error) {
	var out [32]byte
	tree, err := r.Action.wire()
	if err != nil {
		return out, err
	}
	data, err := appendMsgpack(nil, tree)
	if err != nil {
		return out, err
	}
	data = append(binary.BigEndian.AppendUint64(data, r.Nonce), 0x00)
	if r.ExpiresAfterMs > 0 {
		data = binary.BigEndian.AppendUint64(append(data, 0x00), uint64(r.ExpiresAfterMs))
	}
	copy(out[:], keccak(data))
	return out, nil
}

func agentDigest(connection [32]byte, mainnet bool) [32]byte {
	source := "b"
	if mainnet {
		source = "a"
	}
	domainType := keccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	chain := big.NewInt(1337).FillBytes(make([]byte, 32))
	domain := keccak(domainType, keccak([]byte("Exchange")), keccak([]byte("1")), chain, make([]byte, 32))
	agent := keccak(keccak([]byte("Agent(string source,bytes32 connectionId)")), keccak([]byte(source)), connection[:])
	var out [32]byte
	copy(out[:], keccak([]byte{0x19, 0x01}, domain, agent))
	return out
}

func Sign(key *Key, r Request) (Signed, error) {
	var out Signed
	if key == nil || key.priv == nil {
		return out, errKey
	}
	if r.Action == nil {
		return out, errors.New("the request has no action")
	}
	tree, err := r.Action.wire()
	if err != nil {
		return out, fmt.Errorf("encode %s: %w", r.Action.Type(), err)
	}
	if out.ActionHash, err = ActionHash(r); err != nil {
		return out, fmt.Errorf("encode %s: %w", r.Action.Type(), err)
	}
	out.Digest = agentDigest(out.ActionHash, r.Mainnet)
	compact := ecdsa.SignCompact(key.priv, out.Digest[:], false)
	signature := object{{"r", minimalHex(compact[1:33])}, {"s", minimalHex(compact[33:65])}, {"v", uint64(compact[0])}}
	var expires any
	if r.ExpiresAfterMs > 0 {
		expires = uint64(r.ExpiresAfterMs)
	}
	out.Body, err = appendJSON(nil, object{{"action", tree}, {"nonce", r.Nonce}, {"signature", signature}, {"vaultAddress", nil}, {"expiresAfter", expires}})
	if err != nil {
		return Signed{}, fmt.Errorf("encode %s: %w", r.Action.Type(), err)
	}
	return out, nil
}

func minimalHex(b []byte) string {
	return "0x" + new(big.Int).SetBytes(b).Text(16)
}
