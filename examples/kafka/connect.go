package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
)

var errNoBrokers = errors.New("set KAFKA_BROKERS, see README.md")

// brokersOf returns the addresses in KAFKA_BROKERS. There is no default, so that nobody gets topics in a real cluster by accident.
func brokersOf() ([]string, error) {
	brokers := os.Getenv("KAFKA_BROKERS")
	if brokers == "" {
		return nil, errNoBrokers
	}
	return strings.Split(brokers, ","), nil
}

// createTopic creates a topic with a new name that begins with the prefix, and returns the name.
func createTopic(ctx context.Context, brokers []string, prefix string, partitions int32) (topic string, err error) {
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		return "", err
	}
	defer client.Close()
	topic = prefix + strings.ToLower(rand.Text())
	// -1 is the number of copies that the brokers are configured for
	if _, err := kadm.NewClient(client).CreateTopic(ctx, partitions, -1, nil, topic); err != nil {
		return "", fmt.Errorf("create topic: %w", err)
	}
	return topic, nil
}

// deleteTopic deletes a topic and the group with the same name. It has its own time limit, so that it works after the program was told
// to stop.
func deleteTopic(brokers []string, topic string) error {
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		return err
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admin := kadm.NewClient(client)
	_, _ = admin.DeleteGroup(ctx, topic) // there is none if nobody has received anything
	if _, err := admin.DeleteTopic(ctx, topic); err != nil {
		return fmt.Errorf("delete topic %s: %w", topic, err)
	}
	return nil
}
