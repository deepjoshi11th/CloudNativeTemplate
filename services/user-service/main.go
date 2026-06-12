package main

import amqp "github.com/rabbitmq/amqp091-go"
import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"github.com/remychantenay/slog-otel"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
)

// initTracer configures OTLP/gRPC exporter to send traces to the OpenTelemetry Collector.
func initTracer() func() {
	ctx := context.Background()
	endpoint := os.Getenv("OTEL_COLLECTOR_ENDPOINT")
	if endpoint == "" {
		// Cluster-local collector service (namespace: monitoring)
		endpoint = "opentelemetry-collector.monitoring.svc.cluster.local:4317"
	}

	insecure := true
	if v := os.Getenv("OTEL_INSECURE"); v == "false" {
		insecure = false
	}

	opts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(endpoint)}
	if insecure {
		opts = append(opts, otlptracegrpc.WithInsecure())
	}

	exporter, err := otlptracegrpc.New(ctx, opts...)
	if err != nil {
		panic(err)
	}

	tp := trace.NewTracerProvider(
		trace.WithBatcher(exporter),
		trace.WithResource(resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName("user-service"),
		)),
	)
	otel.SetTracerProvider(tp)

	return func() {
		_ = tp.Shutdown(ctx)
	}
}

// initRedis creates a Redis client pointing at the cluster service. Address can be overridden by REDIS_ADDR.
func initRedis(ctx context.Context) (*redis.Client, error) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		// Service in namespace 'redis' created by helm chart: redis-ha
		addr = "redis-ha.redis.svc.cluster.local:6379"
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: "Zcl2VoxIFnHpMfd5qMyWmbjz",
	})

	// quick ping to validate connectivity
	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, err
	}

	return rdb, nil
}

func initRabbitMQ(ctx context.Context) (*amqp.Connection, *amqp.Channel, string, error) {
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		url = "amqp://client-rmq:password-pnvd@my-rabbitmq.rabbitmq-system.svc.cluster.local:5672/mq_vhost"
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, nil, "", err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, nil, "", err
	}

	queue := os.Getenv("RABBITMQ_QUEUE")
	if queue == "" {
		queue = "user-events"
	}

	_, err = ch.QueueDeclare(
		queue,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		nil,   // args
	)
	if err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return nil, nil, "", err
	}

	return conn, ch, queue, nil
}

func startRabbitConsumer(ctx context.Context, ch *amqp.Channel, queue string) {
	go func() {
		msgs, err := ch.Consume(
			queue,
			"",    // consumer
			true,  // auto-ack
			false, // exclusive
			false, // no-local
			false, // no-wait
			nil,
		)
		if err != nil {
			slog.Error("rabbitmq consume failed", "err", err)
			return
		}
		for d := range msgs {
			slog.Info("rabbitmq message received",
				"queue", queue,
				"body", string(d.Body),
			)
		}
	}()
}

func main() {
	ctx := context.Background()

	// Initialize tracing and ensure shutdown on exit
	cleanup := initTracer()
	defer cleanup()

	// Initialize Redis client
	rdb, err := initRedis(ctx)
	if err != nil {
		log.Printf("WARN: could not connect to Redis: %v", err)
	} else {
		slog.Info("Connected to Redis", "addr", os.Getenv("REDIS_ADDR"))
	}

	// Initialize RabbitMQ producer + consumer
	conn, ch, queue, rerr := initRabbitMQ(ctx)
	if rerr != nil {
		slog.Error("WARN: could not initialize RabbitMQ", "err", rerr)
	} else {
		slog.Info("Connected to RabbitMQ", "queue", queue)
		startRabbitConsumer(ctx, ch, queue)
		defer func() {
			_ = ch.Close()
			_ = conn.Close()
		}()
	}

	// Create a JSON slog handler that also injects trace/span IDs
	baseHandler := slog.NewJSONHandler(os.Stdout, nil)
	otelHandler := slogotel.OtelHandler{Next: baseHandler}
	logger := slog.New(&otelHandler)
	slog.SetDefault(logger)

	// Expose Prometheus metrics
	http.Handle("/metrics", promhttp.Handler())

	// simple HTTP handler that uses tracing, structured logging, Redis and publishes a Kafka event
	http.HandleFunc("/user", func(resp http.ResponseWriter, req *http.Request) {
		tracer := otel.Tracer("user-service")
		ctx, span := tracer.Start(req.Context(), "GET /user")
		defer span.End()

		span.SetAttributes(attribute.String("http.method", "GET"))
		req = req.WithContext(ctx)

		reqID := req.Header.Get("X-Request-Id")
		if reqID == "" {
			reqID = "unknown"
		}

		slog.InfoContext(ctx, "Processing request", "request_id", reqID)

		visits := int64(0)
		if rdb != nil {
			v, err := rdb.Incr(ctx, "user:visits").Result()
			if err != nil {
				slog.ErrorContext(ctx, "Redis INCR failed", "err", err)
				span.SetAttributes(attribute.String("redis.error", err.Error()))
			} else {
				visits = v
				span.SetAttributes(attribute.Int64("redis.user_visits", visits))
			}
		}

		// Publish a simple user event to RabbitMQ (non-blocking best-effort)
		if ch != nil {
			event := map[string]interface{}{"id": 1, "visits": visits, "time": time.Now().UTC().Format(time.RFC3339)}
			b, _ := json.Marshal(event)
			err := ch.PublishWithContext(ctx,
				"",    // exchange
				queue, // routing key = queue
				false,
				false,
				amqp.Publishing{
					ContentType: "application/json",
					Body:        b,
				},
			)
			if err != nil {
				slog.ErrorContext(ctx, "rabbitmq publish failed", "err", err)
				span.SetAttributes(attribute.String("rabbitmq.error", err.Error()))
			} else {
				span.SetAttributes(attribute.String("rabbitmq.queue", queue))
			}
		}

		resp.Header().Set("Content-Type", "application/json")
		resp.WriteHeader(http.StatusOK)
		_, _ = resp.Write([]byte(fmt.Sprintf(`{"id": 1, "name": "Gopher", "visits": %s}`, strconv.FormatInt(visits, 10))))

		slog.InfoContext(ctx, "Response sent", "request_id", reqID, "visits", visits)
	})

	slog.Info("Service with OTel ready on port 8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}
