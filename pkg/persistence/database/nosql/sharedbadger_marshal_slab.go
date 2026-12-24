// 本文件提供可靠写入批并行 JSON 序列化辅助，直接复用 core/pkg/json.Marshal 快路径，兼容 jsonv2 与标准 json-iterator 构建模式。
package nosql

import (
	"runtime"
	"sync"

	"github.com/digitalwayhk/core/pkg/json"
)

const parallelMarshalThreshold = 32

// marshalBatchParallel 将待写入 wrapper 列表直接通过 core/pkg/json.Marshal 序列化为独立字节切片。
// 避免 Encoder 包装的额外反射/分配开销；当条目数 >= parallelMarshalThreshold 且 GOMAXPROCS > 1 时按最多 4 worker 并行编码。
func marshalBatchParallel[T any](items []*T) ([][]byte, error) {
	n := len(items)
	if n == 0 {
		return nil, nil
	}
	out := make([][]byte, n)
	workers := 1
	if n >= parallelMarshalThreshold {
		if procs := runtime.GOMAXPROCS(0); procs > 1 {
			workers = procs
			if workers > 4 {
				workers = 4
			}
			if maxByItems := n / 16; workers > maxByItems {
				workers = maxByItems
				if workers < 1 {
					workers = 1
				}
			}
		}
	}
	if workers == 1 {
		for i, item := range items {
			b, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			out[i] = b
		}
		return out, nil
	}
	errs := make([]error, workers)
	var wg sync.WaitGroup
	chunk := (n + workers - 1) / workers
	for w := range workers {
		lo := w * chunk
		hi := lo + chunk
		if hi > n {
			hi = n
		}
		if lo >= hi {
			continue
		}
		wg.Add(1)
		go func(worker, startIdx, endIdx int) {
			defer wg.Done()
			for i := startIdx; i < endIdx; i++ {
				b, err := json.Marshal(items[i])
				if err != nil {
					errs[worker] = err
					return
				}
				out[i] = b
			}
		}(w, lo, hi)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
