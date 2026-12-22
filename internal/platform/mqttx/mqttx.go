// Package mqttx is c2-server's connection to the Mosquitto broker: one
// client that reconnects by itself and re-subscribes after every reconnect.
package mqttx

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/rs/zerolog"
)

type Options struct {
	URL      string // tcp://mosquitto:1883
	Username string
	Password string
	ClientID string
}

// Handler receives one message. It runs on the client's delivery goroutine,
// so it must not block for long.
type Handler = func(topic string, payload []byte)

type Client struct {
	c   mqtt.Client
	log zerolog.Logger

	mu       sync.Mutex
	subs     map[string]sub
	connects int // successful (re)connections so far
}

type sub struct {
	qos byte
	h   Handler
}

// Connect dials the broker, retrying until ctx is done.
func Connect(ctx context.Context, o Options, log zerolog.Logger) (*Client, error) {
	cl := &Client{log: log, subs: map[string]sub{}}
	opts := mqtt.NewClientOptions().
		AddBroker(o.URL).
		SetClientID(o.ClientID).
		SetUsername(o.Username).
		SetPassword(o.Password).
		SetCleanSession(true).
		SetOrderMatters(false).
		SetKeepAlive(30 * time.Second).
		SetConnectTimeout(10 * time.Second).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(30 * time.Second).
		SetConnectRetry(true).
		SetConnectRetryInterval(3 * time.Second).
		SetOnConnectHandler(cl.onConnect).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			log.Warn().Err(err).Msg("mqtt connection lost")
		})
	cl.c = mqtt.NewClient(opts)
	tok := cl.c.Connect()
	select {
	case <-tok.Done():
		if err := tok.Error(); err != nil {
			return nil, fmt.Errorf("mqtt connect: %w", err)
		}
	case <-ctx.Done():
		cl.c.Disconnect(0)
		return nil, ctx.Err()
	}
	return cl, nil
}

func (cl *Client) onConnect(c mqtt.Client) {
	cl.log.Info().Msg("mqtt connected")
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.connects++
	for topic, s := range cl.subs {
		if tok := c.Subscribe(topic, s.qos, wrap(s.h)); tok.WaitTimeout(10*time.Second) && tok.Error() != nil {
			cl.log.Error().Err(tok.Error()).Str("topic", topic).Msg("mqtt resubscribe")
		}
	}
}

func wrap(h Handler) mqtt.MessageHandler {
	return func(_ mqtt.Client, m mqtt.Message) { h(m.Topic(), m.Payload()) }
}

// Subscribe adds a subscription that survives reconnects.
func (cl *Client) Subscribe(ctx context.Context, topic string, qos byte, h Handler) error {
	cl.mu.Lock()
	cl.subs[topic] = sub{qos: qos, h: h}
	cl.mu.Unlock()
	return wait(ctx, cl.c.Subscribe(topic, qos, wrap(h)))
}

func (cl *Client) Publish(ctx context.Context, topic string, qos byte, payload []byte) error {
	return wait(ctx, cl.c.Publish(topic, qos, false, payload))
}

func (cl *Client) IsConnected() bool { return cl.c.IsConnectionOpen() }

// Connects returns how many times the client has connected so far.
func (cl *Client) Connects() int {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cl.connects
}

// WaitReconnect waits until the client has connected more than `since`
// times (see Connects), i.e. it is back after the broker dropped it.
func (cl *Client) WaitReconnect(ctx context.Context, since int) error {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		cl.mu.Lock()
		n := cl.connects
		cl.mu.Unlock()
		if n > since && cl.c.IsConnectionOpen() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("mqtt reconnect: %w", ctx.Err())
		case <-t.C:
		}
	}
}

func (cl *Client) Close() { cl.c.Disconnect(1000) }

var errTimeout = errors.New("mqtt: timed out")

func wait(ctx context.Context, tok mqtt.Token) error {
	select {
	case <-tok.Done():
		return tok.Error()
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(15 * time.Second):
		return errTimeout
	}
}
