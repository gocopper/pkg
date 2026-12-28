package cjobs

import "github.com/google/wire"

// WireModule provides Queue and Runner. An app that runs jobs must also provide a Registry, and
// every app must provide a cpubsub.PubSub.
var WireModule = wire.NewSet(
	LoadConfig,
	wire.Struct(new(NewQueueParams), "*"),
	NewQueue,
	wire.Struct(new(NewRunnerParams), "*"),
	NewRunner,
)
