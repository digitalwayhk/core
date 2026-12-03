//go:build !goexperiment.jsonv2

package json

import (
	"io"

	jsoniter "github.com/json-iterator/go"
)

var (
	// 使用兼容标准库的配置
	json = jsoniter.ConfigCompatibleWithStandardLibrary
)

// Marshal 替代 encoding/json.Marshal
func Marshal(v interface{}) ([]byte, error) {
	return json.Marshal(v)
}

// Unmarshal 替代 encoding/json.Unmarshal
func Unmarshal(data []byte, v interface{}) error {
	return json.Unmarshal(data, v)
}

// MarshalToString 直接返回字符串
func MarshalToString(v interface{}) (string, error) {
	return json.MarshalToString(v)
}

// UnmarshalFromString 从字符串解析
func UnmarshalFromString(str string, v interface{}) error {
	return json.UnmarshalFromString(str, v)
}

// MarshalDeterministic 按确定性顺序序列化（用于指纹与哈希计算）。
func MarshalDeterministic(v interface{}) ([]byte, error) {
	return json.Marshal(v)
}

// MarshalWrite 将值序列化写入 io.Writer。
func MarshalWrite(w io.Writer, v interface{}) error {
	return json.NewEncoder(w).Encode(v)
}

// UnmarshalRead 从 io.Reader 流式读取并反序列化。
func UnmarshalRead(r io.Reader, v interface{}) error {
	return json.NewDecoder(r).Decode(v)
}
