// Package cjobs runs work in the background. Jobs are saved in the app's own Postgres database, tried
// again when they fail, and picked up by another copy of the app when the one running them dies.
//
// # Setting it up
//
// The app needs a Postgres database, set up with copper's csql package and the pgx or postgres dialect.
//
// 1. Copy migration.sql from this package into the app's migrations folder under the next free number,
// for example migrations/0002_cjobs.sql, and run the app's migrations.
//
// 2. Write a handler for each kind of job:
//
//	type WelcomeEmail struct {
//		UserID string `json:"user_id"`
//	}
//
//	type WelcomeEmailHandler struct {
//		Mailer cmailer.Mailer
//	}
//
//	func (h *WelcomeEmailHandler) Kind() cjobs.Kind {
//		return cjobs.Kind{Name: "welcome-email"}
//	}
//
//	func (h *WelcomeEmailHandler) Run(ctx context.Context, job *cjobs.Job) error {
//		var email WelcomeEmail
//
//		err := job.Decode(&email)
//		if err != nil {
//			return cjobs.NoRetry(err)
//		}
//
//		// Send the email. Returning an error makes the job run again later.
//		return nil
//	}
//
// 3. Gather the handlers in a Registry:
//
//	func NewJobRegistry(welcome *WelcomeEmailHandler) cjobs.Registry {
//		return cjobs.Registry{
//			Handlers: []cjobs.Handler{welcome},
//		}
//	}
//
// 4. Add the package to the wire.NewSet in the app's cmd/app/wire.go, and have InitServer return the
// Runner next to the HTTP server:
//
//	type Runners struct {
//		Server *chttp.Server
//		Jobs   *cjobs.Runner
//	}
//
//	func InitServer(*copper.App) (*Runners, error) {
//		panic(wire.Build(WireModule))
//	}
//
//	var WireModule = wire.NewSet(
//		// ... what the app already has, with csql.WireModule
//		cpubsub.WireModuleLocal,
//		cjobs.WireModule,
//		NewJobRegistry,
//		wire.Struct(new(WelcomeEmailHandler), "*"),
//		wire.Struct(new(Runners), "*"),
//	)
//
// 5. Start both in cmd/app/main.go:
//
//	app.Start(runners.Server, runners.Jobs)
//
// Then ask for a *cjobs.Queue wherever the app adds jobs:
//
//	job, err := queue.Add(ctx, cjobs.AddParams{
//		Kind:    "welcome-email",
//		Payload: WelcomeEmail{UserID: user.ID},
//		Record:  "user:" + user.ID,
//	})
//
// If ctx has a transaction, as it does in a request that goes through csql.TxMiddleware or inside
// Querier.InTx, the job exists only if that transaction commits.
//
// The one setting goes in the app's config. This is its default:
//
//	[cjobs]
//	max_concurrency = 4 # how many jobs one copy of the app runs at once
//
// # What happens to a job
//
// A job is tried up to 10 times. It waits 10 seconds after the first failed try, and twice as long
// after each one that follows, up to an hour. An error, a panic and a try that is cut off by a crash
// all count as failed tries. After the last one the job is saved as failed, with its last error, and
// Registry.OnFailed is called. It stays in the table, and Queue.RunAgain starts it over. A handler can
// return NoRetry to give up at once, or CheckLater if the job isn't ready.
//
// One try may take 30 seconds. After that its context is cancelled, so pass the context on to
// everything the handler calls. Kind changes this limit and the number of tries, and also sets the
// kind's priority and how many of its jobs run at once.
//
// A job can run more than once, so make handlers safe to repeat. If a copy of the app dies, another
// one, or the same one started again, picks up its jobs in about a minute and a quarter. When the app
// is stopped normally, it starts no new jobs and waits up to 30 seconds for those that are running. One
// that is still not done is picked up in the same way, and that try isn't counted.
//
// Queue.Add explains how a key keeps the same work from being done twice, Queue.List and Queue.Count
// find jobs, and Queue.Listen hears of their changes.
//
// # More than one copy
//
// Any number of copies can run jobs from one database, and need nothing else to share them. A copy
// takes only the kinds it has handlers for, and the others keep waiting. All copies must agree on the
// settings of a Kind.
//
// To run jobs in a program of its own, build a *cjobs.Runner there, pass it alone to app.Start, and
// leave the Runner and Registry out of the web app, which then only needs a *cjobs.Queue. With
// cpubsub.WireModuleRedis in both programs instead of WireModuleLocal, added jobs start at once.
// Without Redis they start within three seconds.
package cjobs
