// Package app wires the parts of NimbusDb together and runs them:
// configuration, NATS connection, object storage, request handling and the HTTP endpoints.
package app

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/db"
	"NimbusDb/health"
	"NimbusDb/metrics"
	"NimbusDb/version"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
)

// connectionName is how NimbusDb shows up in the connection list of the NATS server.
const connectionName = "nimbusdb"

// Options changes how an App is built. The zero value is what production uses.
type Options struct {
	// NATSOptions are added after the standard connection options.
	// Tests use them to shorten reconnect timers.
	NATSOptions []nats.Option
}

// App is a running NimbusDb instance. Create it with New, stop it with Shutdown.
type App struct {
	// cfg is the application configuration.
	cfg *configurations.Config
	// metrics holds the metrics of this instance.
	metrics *metrics.Metrics
	// nc is the NATS connection, owned by the App.
	nc *nats.Conn
	// server answers the requests.
	server *db.Server
	// http serves health, readiness and metrics.
	http *health.Server
	// stopping is set when Shutdown begins. It makes the instance not ready.
	stopping atomic.Bool
	// closed is closed when the NATS connection has been closed for good.
	closed chan struct{}
}

// New starts a NimbusDb instance: it connects to NATS, checks the bucket, starts
// answering requests and then starts the HTTP server. When New fails, everything it
// had started is stopped again.
//
// params:
//   - ctx: Ends the check of the bucket early
//   - cfg: A validated configuration
//   - opts: Adjustments for tests; use Options{} otherwise
//
// return:
//   - *App: The running instance
//   - error: An error that says which part could not be started
func New(ctx context.Context, cfg *configurations.Config, opts Options) (*App, error) {
	a := &App{
		cfg: cfg,
		metrics: metrics.New(metrics.BuildInfo{
			Version:   version.Version,
			Commit:    version.Commit,
			GoVersion: version.GoVersion,
		}),
		closed: make(chan struct{}),
	}

	if err := a.connectNATS(opts.NATSOptions); err != nil {
		return nil, err
	}
	if err := a.startServer(ctx); err != nil {
		a.nc.Close()
		return nil, err
	}

	a.http = health.NewServer(cfg.HealthPort, a.Ready, a.metrics.Handler())
	if err := a.http.Start(); err != nil {
		return nil, errors.Join(err, a.Shutdown())
	}
	return a, nil
}

// connectNATS establishes the connection to the NATS server using the configuration.
// The connection reconnects forever: NimbusDb is of no use without NATS, and giving up
// after the default two minutes would turn every longer NATS outage into a dead instance.
// It also keeps trying after repeated authentication errors, so the instance survives
// a period in which NATS refuses its credentials. The credentials are read once at
// startup: new credentials need a restart.
// params:
//   - extra: Options added after the standard ones
//
// return:
//   - error: An error if the first connection attempt failed. It does not contain credentials.
func (a *App) connectNATS(extra []nats.Option) error {
	options := []nats.Option{
		nats.Name(connectionName),
		nats.MaxReconnects(-1),
		nats.IgnoreAuthErrorAbort(),
		nats.DisconnectErrHandler(a.onDisconnect),
		nats.ReconnectHandler(a.onReconnect),
		nats.ClosedHandler(a.onClosed),
		nats.ErrorHandler(a.onError),
	}
	// nats.go 1.56 connects without credentials when it is given empty ones, but it
	// does not document that. So empty credentials are not passed on at all.
	if a.cfg.NATS.Creds != "" {
		options = append(options, nats.UserCredentialBytes([]byte(a.cfg.NATS.Creds)))
	}
	options = append(options, extra...)

	safeURL := configurations.RedactNATSURL(a.cfg.NATS.URL)
	nc, err := nats.Connect(a.cfg.NATS.URL, options...)
	if err != nil {
		return fmt.Errorf("failed to connect to NATS at %s: %w", safeURL, err)
	}
	a.nc = nc
	a.metrics.NATSConnected.Set(1)
	log.Info().Str("url", safeURL).Str("server", nc.ConnectedServerName()).Msg("Connected to NATS")
	return nil
}

// startServer checks the bucket and starts answering requests.
func (a *App) startServer(ctx context.Context) error {
	blobClient, err := blob.NewClient(a.cfg)
	if err != nil {
		return fmt.Errorf("failed to create blob client: %w", err)
	}
	if err := a.checkBucket(ctx, blobClient); err != nil {
		return err
	}

	// In single mode this node serves every shard.
	shardIDs := make([]uint16, a.cfg.ShardCount)
	for i := range shardIDs {
		shardIDs[i] = uint16(i)
	}

	a.server, err = db.NewServer(a.cfg, a.nc, blobClient, a.metrics, configurations.NewState(shardIDs))
	if err == nil {
		err = a.server.Start()
	}
	return err
}

// checkBucket makes sure before the first request that the bucket can be used.
// A definite no fails the start: it is a mistake in the configuration or in the object
// store, and nothing but an operator will change it. Without a clear answer the server
// starts all the same. The object store can be back at any time, and until then
// requests are answered with 503, as in every later outage.
//
// params:
//   - ctx: Ends the check early
//   - client: The storage client
//
// return:
//   - error: An error that names the bucket and the setting if the object store said no
func (a *App) checkBucket(ctx context.Context, client *blob.Client) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Db.RequestTimeout)
	defer cancel()
	err := client.CheckBucket(ctx)
	switch {
	case err == nil:
		log.Info().Str("bucket", a.cfg.Blob.Bucket).Msg("The object store serves the bucket")
	case errors.Is(err, blob.ErrUnavailable):
		log.Warn().Err(err).Str("bucket", a.cfg.Blob.Bucket).
			Msg("The object store gave no clear answer about the bucket; starting anyway, requests get 503 until it does")
	default:
		hint := ""
		if errors.Is(err, blob.ErrAccessDenied) {
			// AWS S3 answers like this for the missing object of the check when the key may
			// read but not list. Such a key is refused on purpose: with it no missing object
			// could be told from a forbidden one.
			hint = " (the storage key lacks s3:GetObject on the objects of the bucket, or s3:ListBucket on the bucket)"
		}
		return fmt.Errorf("cannot use the bucket %q of the setting blob.bucket (BLOB_BUCKET)%s: %w", a.cfg.Blob.Bucket, hint, err)
	}
	return nil
}

// onDisconnect is called by nats.go when the connection ends: when it is lost, in which
// case nats.go reconnects on its own, and also at the end of a shutdown.
func (a *App) onDisconnect(_ *nats.Conn, err error) {
	a.metrics.NATSConnected.Set(0)
	if a.stopping.Load() {
		log.Info().Msg("Disconnected from NATS")
		return
	}
	log.Warn().Err(err).Msg("Disconnected from NATS, reconnecting")
}

// onReconnect is called by nats.go when the connection is back. Subscriptions are restored by nats.go.
func (a *App) onReconnect(nc *nats.Conn) {
	a.metrics.NATSConnected.Set(1)
	a.metrics.NATSReconnects.Inc()
	log.Info().Str("server", nc.ConnectedServerName()).Msg("Reconnected to NATS")
}

// onClosed is called by nats.go once, when the connection is closed and will not come back.
func (a *App) onClosed(_ *nats.Conn) {
	a.metrics.NATSConnected.Set(0)
	close(a.closed)
}

// onError is called by nats.go for errors that belong to no call, such as a
// permission violation or a subscription that drops messages because it is too slow.
func (a *App) onError(_ *nats.Conn, sub *nats.Subscription, err error) {
	// The server publishes nothing but replies. NATS refuses one when its subject is
	// not in the publish permission of the server's user, which should cover the
	// inboxes of all clients. The client of such a request waits in vain, so it is
	// counted here, where somebody can see it.
	if isPublishDenied(err) {
		a.metrics.ReplyPermissionErrors.Inc()
	}
	event := log.Error().Err(err)
	if sub != nil {
		event = event.Str("subject", sub.Subject)
	}
	event.Msg("NATS reported an error")
}

// isPublishDenied reports whether an asynchronous NATS error says that the NATS server
// refused a message this connection published. nats.go has one error for all
// permission violations; only its text tells a publish from a subscription.
func isPublishDenied(err error) bool {
	return errors.Is(err, nats.ErrPermissionViolation) && strings.Contains(strings.ToLower(err.Error()), "publish")
}

// Ready reports whether this instance can take requests: it is connected to NATS and
// not shutting down. The object store is left out on purpose. It is shared by all
// instances, so an outage would mark every instance not ready at the same moment;
// storage problems show up in replies and metrics instead.
//
// return:
//   - bool: True if requests can be served
func (a *App) Ready() bool {
	return !a.stopping.Load() && a.nc.IsConnected()
}

// HTTPAddr returns the address of the HTTP server for health, readiness and metrics.
//
// return:
//   - string: The address, for example "[::]:8080"
func (a *App) HTTPAddr() string {
	return a.http.Addr()
}

// Shutdown stops the instance gracefully within shutdownTimeout.
// The order matters: mark not ready, let the db server answer everything it has
// received, drain the NATS connection so the last replies reach the NATS server, and
// stop the HTTP server last so the shutdown can be observed until the end.
// If the limit is reached the NATS connection is closed anyway and an error is returned.
//
// return:
//   - error: An error if the shutdown was not clean; requests may then be unanswered
func (a *App) Shutdown() error {
	// Mark as not ready to stop accepting new requests
	a.stopping.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.ShutdownTimeout)
	defer cancel()

	err := a.server.Shutdown(ctx)
	if err == nil {
		err = a.drainNATS(ctx)
	}
	if err != nil {
		log.Warn().Dur("timeout", a.cfg.ShutdownTimeout).Msg("Graceful shutdown did not finish in time, closing NATS connection")
		a.nc.Close()
	}
	return errors.Join(err, a.http.Shutdown(ctx))
}

// drainNATS flushes buffered replies to the NATS server and closes the connection.
func (a *App) drainNATS(ctx context.Context) error {
	// Drain works in the background and ends with the closed handler. It fails right
	// away when the connection is closed or reconnecting; nats.go then closes the
	// connection, so the closed handler runs in that case too.
	log.Info().Msg("Draining NATS connection...")
	if err := a.nc.Drain(); err != nil {
		log.Warn().Err(err).Msg("NATS connection could not be drained, replies may be lost")
	}

	select {
	case <-a.closed:
		return nil
	case <-ctx.Done():
		return errors.New("shutdown limit reached before the NATS connection was drained")
	}
}
