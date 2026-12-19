package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"src.solsynth.dev/solsynth/maidcafe/internal/cloud"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/database"
	"src.solsynth.dev/solsynth/maidcafe/internal/eventbus"
	"src.solsynth.dev/solsynth/maidcafe/internal/ring"
	"src.solsynth.dev/solsynth/maidcafe/internal/server"
	dyauth "src.solsynth.dev/sosys/lighthouse/shared/pkg/auth"
	"src.solsynth.dev/sosys/lighthouse/shared/platform/discovery"
	gen "src.solsynth.dev/sosys/lighthouse/shared/proto"
)

func main() {
	configPath := flag.String("config", "", "configuration file path")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatal().Err(err).Msg("load config")
	}
	if err := cfg.ValidateCloud(); err != nil {
		log.Fatal().Err(err).Msg("validate cloud config")
	}

	db, err := database.Open(cfg)
	if err != nil {
		log.Fatal().Err(err).Msg("open database")
	}
	defer db.Close()
	if err := db.AutoMigrate(); err != nil {
		log.Fatal().Err(err).Msg("migrate database")
	}

	// files is the fleet certificate material every outbound dial presents:
	// the CA bundle verifies peers, the client certificate satisfies services
	// that enforce mutual TLS.
	files := cfg.ClientFiles()

	provider, err := discovery.NewRemoteProvider(cfg.Discovery.Target, files)
	if err != nil {
		log.Fatal().Err(err).Msg("initialize service discovery")
	}
	defer provider.Close()
	resolver := discovery.NewResolver(provider, nil)
	discovery.RegisterResolver(resolver)
	authTarget := discovery.Target(cfg.Discovery.Service)

	authenticator, err := dyauth.NewGrpcTokenAuthenticator(dyauth.GrpcAuthDialConfig{
		Target:        authTarget,
		UseTLS:        true,
		TLSSkipVerify: cfg.Auth.TLSSkipVerify,
		CAFile:        files.CAFile,
		CertFile:      files.CertFile,
		KeyFile:       files.KeyFile,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("initialize auth")
	}
	accounts, accountConn, err := cloud.NewAccountClient(authTarget, cfg.Auth.TLSSkipVerify, files)
	if err != nil {
		log.Fatal().Err(err).Msg("initialize account client")
	}
	defer accountConn.Close()

	workspaceTarget := discovery.Target(cfg.Discovery.WorkspaceService)
	workspaces, workspaceConn, err := cloud.NewWorkspaceClient(workspaceTarget, cfg.Workspace.TLSSkipVerify, files)
	if err != nil {
		log.Fatal().Err(err).Msg("initialize workspace client")
	}
	defer workspaceConn.Close()

	var publishers cloud.FanoutPublisher
	bus, err := eventbus.New(cfg.Eventbus.URL, cfg.App.Name, cfg.Eventbus.SubjectPrefix)
	if err != nil {
		log.Warn().Err(err).Msg("eventbus unavailable; continuing without NATS fan-out")
	} else if bus != nil {
		publishers = append(publishers, bus)
		defer bus.Close()
	}
	if strings.TrimSpace(cfg.Ring.Target) != "" {
		ringClient, err := ring.NewClient(
			cfg.Ring.Target,
			cfg.Ring.UseTLS,
			cfg.Ring.TLSSkipVerify,
			files,
		)
		if err != nil {
			log.Fatal().Err(err).Msg("initialize Metoer push client")
		}
		publishers = append(publishers, ringClient)
		defer ringClient.Close()
	}

	var publisher cloud.PushPublisher
	if len(publishers) > 0 {
		publisher = publishers
	}
	svc := cloud.NewService(db, publisher, workspaces)
	svc.SetAccountClient(accounts)
	router := server.NewRouter(cfg, svc, authenticator)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go svc.RunAgentRelay(ctx)

	// Metric retention: prune rows older than each workspace's
	// metrics_retention_days quota, once at startup then hourly.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		prune := func() {
			if err := svc.PruneMetrics(ctx); err != nil {
				log.Warn().Err(err).Msg("metric retention prune")
			}
		}
		prune()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				prune()
			}
		}
	}()
	// Agent operations: expire overdue requests and release stale leases.
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := svc.ExpireAgentOperations(ctx, now.UTC()); err != nil {
					log.Warn().Err(err).Msg("agent operation expiry sweep")
				}
			}
		}
	}()
	// Terminal sessions: fail never-attached sessions and prune finished rows,
	// once at startup then every minute.
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		sweep := func() {
			if err := svc.SweepTerminalSessions(ctx, time.Now().UTC()); err != nil {
				log.Warn().Err(err).Msg("terminal session sweep")
			}
		}
		sweep()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sweep()
			}
		}
	}()
	disconnectAfter := cfg.Cloud.DaemonDisconnectAfter
	if disconnectAfter <= 0 {
		disconnectAfter = cloud.DefaultDaemonDisconnectAfter
	}
	disconnectCooldown := cfg.Cloud.DaemonDisconnectNotificationCooldown
	if disconnectCooldown <= 0 {
		disconnectCooldown = cloud.DefaultDaemonDisconnectNotificationCooldown
	}
	alarmCheckInterval := cfg.Cloud.AlarmCheckInterval
	if alarmCheckInterval <= 0 {
		alarmCheckInterval = cloud.DefaultAlarmCheckInterval
	}
	go func() {
		ticker := time.NewTicker(alarmCheckInterval)
		defer ticker.Stop()
		check := func() {
			if err := svc.EvaluateDisconnectedDaemonsWithCooldown(ctx, disconnectAfter, disconnectCooldown, time.Now().UTC()); err != nil {
				log.Warn().Err(err).Msg("daemon disconnect alarm evaluation")
			}
		}
		check()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				checkAt := now.UTC()
				if err := svc.EvaluateDisconnectedDaemonsWithCooldown(ctx, disconnectAfter, disconnectCooldown, checkAt); err != nil {
					log.Warn().Err(err).Msg("daemon disconnect alarm evaluation")
				}
			}
		}
	}()

	// Internal mTLS gRPC server for Persona / fleet services.
	var internalGRPC *grpc.Server
	if strings.TrimSpace(cfg.GRPCServer.InternalListen) != "" {
		internalGRPC, err = cloud.NewInternalGRPCServer(svc, cfg.GRPCServer)
		if err != nil {
			log.Fatal().Err(err).Msg("initialize internal grpc server")
		}
		lis, listenErr := net.Listen("tcp", cfg.GRPCServer.InternalListen)
		if listenErr != nil {
			log.Fatal().Err(listenErr).Msg("listen internal grpc")
		}
		go func() {
			if err := internalGRPC.Serve(lis); err != nil && err != grpc.ErrServerStopped {
				log.Error().Err(err).Msg("internal grpc server")
			}
		}()
		log.Info().Str("addr", lis.Addr().String()).Msg("internal mTLS gRPC server listening")
	}

	// Public daemon gRPC shares the public HTTP listener/port.
	publicGRPC := cloud.NewPublicGRPCServer(svc)
	multiplexed := cloud.PublicMultiplexHandler(publicGRPC, router)
	var publicHandler http.Handler = multiplexed
	useTLS := strings.TrimSpace(cfg.HTTP.TLSCertFile) != "" && strings.TrimSpace(cfg.HTTP.TLSKeyFile) != ""
	if !useTLS {
		// Plaintext HTTP listener (typically behind an edge TLS proxy): accept
		// h2c prior-knowledge streams so gRPC still reaches the multiplexer.
		publicHandler = h2c.NewHandler(multiplexed, &http2.Server{})
	}
	httpServer := &http.Server{
		Addr:              ":" + cfg.HTTP.Port,
		Handler:           publicHandler,
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout/WriteTimeout: the public port also carries long-lived
		// bidirectional daemon gRPC streams.
		IdleTimeout: 60 * time.Second,
	}
	go func() {
		var serveErr error
		if useTLS {
			serveErr = httpServer.ListenAndServeTLS(cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile)
		} else {
			serveErr = httpServer.ListenAndServe()
		}
		if serveErr != nil && serveErr != http.ErrServerClosed {
			log.Fatal().Err(serveErr).Msg("cloud server")
		}
	}()

	// Join the Blade discovery fleet so Persona can resolve the internal gRPC
	// endpoint by service name.
	var discoveryConn *grpc.ClientConn
	var discoveryReg *discovery.Registration
	if cfg.Discovery.Register && strings.TrimSpace(cfg.Discovery.Target) != "" {
		conn, dialErr := discovery.Dial(cfg.Discovery.Target, cfg.ClientFiles())
		if dialErr != nil {
			log.Warn().Err(dialErr).Msg("blade discovery unavailable; cloud registration disabled")
		} else {
			discoveryConn = conn
			serviceName := strings.TrimSpace(cfg.Discovery.RegisterService)
			if serviceName == "" {
				serviceName = "maidcafe"
			}
			opts := discovery.Options{
				Service:      serviceName,
				InstanceID:   strings.TrimSpace(cfg.Discovery.RegisterInstanceID),
				HttpEndpoint: strings.TrimSpace(cfg.Discovery.RegisterHTTPEndpoint),
				GrpcEndpoint: strings.TrimSpace(cfg.Discovery.RegisterGRPCEndpoint),
				LeaseSeconds: cfg.Discovery.RegisterLeaseSeconds,
				Weight:       cfg.Discovery.RegisterWeight,
			}
			if opts.InstanceID == "" {
				opts.InstanceID = uuid.NewString()
			}
			if opts.HttpEndpoint == "" {
				scheme := "http"
				if useTLS {
					scheme = "https"
				}
				opts.HttpEndpoint = scheme + "://" + serviceName + ":" + cfg.HTTP.Port
			}
			if opts.GrpcEndpoint == "" && strings.TrimSpace(cfg.GRPCServer.InternalListen) != "" {
				_, port, splitErr := net.SplitHostPort(cfg.GRPCServer.InternalListen)
				if splitErr == nil {
					opts.GrpcEndpoint = serviceName + ":" + port
				}
			}
			if validateErr := discovery.Validate(opts); validateErr != nil {
				log.Warn().Err(validateErr).Msg("blade discovery registration disabled")
			} else {
				discoveryReg = discovery.New(gen.NewDyServiceDiscoveryServiceClient(conn), opts, slog.Default())
				go discoveryReg.Run(ctx)
				log.Info().Str("service", opts.Service).Str("instance_id", opts.InstanceID).Msg("blade discovery registration started")
			}
		}
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if discoveryReg != nil {
		discoveryReg.Deregister(shutdownCtx)
	}
	if discoveryConn != nil {
		_ = discoveryConn.Close()
	}
	_ = httpServer.Shutdown(shutdownCtx)
	publicGRPC.GracefulStop()
	if internalGRPC != nil {
		internalGRPC.GracefulStop()
	}
}
