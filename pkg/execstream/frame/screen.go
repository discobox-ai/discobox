package frame

import (
	"encoding/binary"
	"errors"
)

// ScreenReplayMode selects the sized screen replay on the private shim socket.
const ScreenReplayMode = "screen"

func EncodeScreenReplay(cols, rows uint16, vt []byte) []byte {
	payload := binary.BigEndian.AppendUint16(make([]byte, 0, 4+len(vt)), cols)
	payload = binary.BigEndian.AppendUint16(payload, rows)
	return append(payload, vt...)
}

func DecodeScreenReplay(payload []byte) (ResizePayload, []byte, error) {
	if len(payload) < 4 {
		return ResizePayload{}, nil, errors.New("truncated screen replay")
	}
	size := ResizePayload{Cols: binary.BigEndian.Uint16(payload), Rows: binary.BigEndian.Uint16(payload[2:])}
	if size.Cols == 0 || size.Rows == 0 {
		return ResizePayload{}, nil, errors.New("invalid screen replay dimensions")
	}
	return size, payload[4:], nil
}
