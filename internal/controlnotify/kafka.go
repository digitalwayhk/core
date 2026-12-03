// 本文件使用 Kafka / Redpanda 单分区实时尾部广播框架控制通知（缓存失效与身份吊销）。
package controlnotify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

type kafkaTransport struct {
	topic   string
	pub     *kgo.Client
	sub     *kgo.Client
	recvCh  chan []byte
	errCh   chan error
	failed  atomic.Bool
	once    sync.Once
	cancel  context.CancelFunc
	done    chan struct{}
}

func openKafka(ctx context.Context, cfg config.KafkaMQConfig, topic string) (*kafkaTransport, error) {
	brokers := make([]string, 0, len(cfg.Brokers))
	for _, b := range cfg.Brokers {
		if s := strings.TrimSpace(b); s != "" {
			brokers = append(brokers, s)
		}
	}
	if len(brokers) == 0 {
		return nil, errors.New("internal notification kafka brokers required")
	}
	rf := cfg.ReplicationFactor
	if rf <= 0 {
		rf = int16(min(3, len(brokers)))
	}
	if int(rf) > len(brokers) {
		rf = int16(len(brokers))
	}
	adminClient, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return nil, err
	}
	defer adminClient.Close()
	adm := kadm.NewClient(adminClient)
	if err := adminClient.Ping(ctx); err != nil {
		return nil, err
	}
	retMs := "300000"
	cleanup := "delete"
	_, createErr := adm.CreateTopic(ctx, 1, rf, map[string]*string{
		"retention.ms":   &retMs,
		"cleanup.policy": &cleanup,
	}, topic)
	if createErr != nil && !errors.Is(createErr, kerr.TopicAlreadyExists) {
		// 忽略竞态重复建表，其余错误向上暴露
		meta, metaErr := adm.Metadata(ctx, topic)
		if metaErr != nil || meta.Topics[topic].Err != nil {
			return nil, createErr
		}
	}
	// 等待分区 0 Leader 就绪并取实时末尾位点，仅监听建连后的新广播帧。
	startOffset := kgo.NewOffset().AtEnd()
	listed, listErr := adm.ListEndOffsets(ctx, topic)
	if listErr == nil {
		if lo, ok := listed.Lookup(topic, 0); ok && lo.Err == nil && lo.Offset >= 0 {
			startOffset = kgo.NewOffset().At(lo.Offset)
		}
	}

	pub, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(operationTimeout),
		kgo.ProducerLinger(time.Millisecond),
	)
	if err != nil {
		return nil, err
	}
	sub, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
			topic: {0: startOffset},
		}),
	)
	if err != nil {
		pub.Close()
		return nil, err
	}

	lifetime, cancel := context.WithCancel(context.Background())
	x := &kafkaTransport{
		topic:  topic,
		pub:    pub,
		sub:    sub,
		recvCh: make(chan []byte, 256),
		errCh:  make(chan error, 1),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go x.pollLoop(lifetime)
	return x, nil
}

func (x *kafkaTransport) pollLoop(ctx context.Context) {
	defer close(x.done)
	for {
		fetches := x.sub.PollFetches(ctx)
		if ctx.Err() != nil {
			return
		}
		if errs := fetches.Errors(); len(errs) > 0 {
			for _, fe := range errs {
				if fe.Err != nil && !errors.Is(fe.Err, context.Canceled) {
					x.fail(ErrUnavailable)
					return
				}
			}
		}
		fetches.EachRecord(func(rec *kgo.Record) {
			if rec == nil || validatePayload(rec.Value) != nil {
				return
			}
			select {
			case x.recvCh <- rec.Value:
			case <-ctx.Done():
			default:
				x.fail(ErrUnavailable)
			}
		})
	}
}

func (x *kafkaTransport) fail(err error) {
	if x.failed.CompareAndSwap(false, true) {
		select {
		case x.errCh <- err:
		default:
		}
		x.cancel()
	}
}

func (x *kafkaTransport) Publish(ctx context.Context, data []byte) error {
	if err := validatePayload(data); err != nil {
		return err
	}
	if x.failed.Load() {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	rec := &kgo.Record{Topic: x.topic, Value: data}
	if err := x.pub.ProduceSync(ctx, rec).FirstErr(); err != nil {
		x.fail(ErrUnavailable)
		return ErrUnavailable
	}
	return nil
}

func (x *kafkaTransport) Receive(ctx context.Context) ([]byte, error) {
	select {
	case data := <-x.recvCh:
		return data, nil
	case err := <-x.errCh:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (x *kafkaTransport) Close() error {
	x.once.Do(func() {
		x.failed.Store(true)
		x.cancel()
		x.sub.Close()
		<-x.done
		x.pub.Close()
	})
	return nil
}
