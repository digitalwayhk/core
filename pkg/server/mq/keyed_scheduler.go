package mq

type reliableKeyedWork struct {
	key     string
	id      string
	tailIDs []string
	run     func() error
}

type reliableKeyedFailure struct {
	work reliableKeyedWork
	err  error
}
