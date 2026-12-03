//go:build goexperiment.jsonv2

package json

import (
	stdjson "encoding/json"
	"io"
)

// Marshal 在 GOEXPERIMENT=jsonv2 下直接调用由 encoding/json/v2 引擎驱动的 encoding/json，
// 同时完整保留 DefaultOptionsV1 兼容语义（time.Duration、Determinism 与 Fingerprint）。
func Marshal(v interface{}) ([]byte, error) {
	return stdjson.Marshal(v)
}

// Unmarshal 使用 Go encoding/json/v2 引擎并保持 DefaultOptionsV1 兼容语义。
func Unmarshal(data []byte, v interface{}) error {
	return stdjson.Unmarshal(data, v)
}

// MarshalToString 直接返回字符串。
func MarshalToString(v interface{}) (string, error) {
	b, err := stdjson.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// UnmarshalFromString 从字符串解析。
func UnmarshalFromString(str string, v interface{}) error {
	return stdjson.Unmarshal([]byte(str), v)
}

// MarshalDeterministic 按确定性顺序（DefaultOptionsV1 默认按键排序）序列化。
func MarshalDeterministic(v interface{}) ([]byte, error) {
	return stdjson.Marshal(v)
}

// MarshalWrite 将值序列化写入 io.Writer。
func MarshalWrite(w io.Writer, v interface{}) error {
	return stdjson.NewEncoder(w).Encode(v)
}

// UnmarshalRead 从 io.Reader 流式读取并反序列化。
func UnmarshalRead(r io.Reader, v interface{}) error {
	return stdjson.NewDecoder(r).Decode(v)
}
