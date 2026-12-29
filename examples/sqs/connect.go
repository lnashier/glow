package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

var errNoEndpoint = errors.New("set SQS_ENDPOINT, see README.md")

// connect returns a client for the server in SQS_ENDPOINT. The SDK would call AWS with the credentials it finds on this machine, so
// that happens only if SQS_ENDPOINT is "aws". Any other server gets credentials that are made up.
func connect(ctx context.Context) (*sqs.Client, error) {
	switch endpoint := os.Getenv("SQS_ENDPOINT"); endpoint {
	case "":
		return nil, errNoEndpoint
	case "aws":
		c, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, err
		}
		return sqs.NewFromConfig(c), nil
	default:
		return sqs.New(sqs.Options{
			BaseEndpoint: aws.String(endpoint),
			Region:       "local",
			Credentials:  credentials.NewStaticCredentialsProvider("made-up", "made-up", ""),
		}), nil
	}
}

// createQueue creates a queue and returns its URL. The name is new each time, because SQS doesn't allow the name of a deleted queue
// again for a minute.
func createQueue(ctx context.Context, client *sqs.Client, prefix string, fifo bool) (url string, err error) {
	name := prefix + strings.ToLower(rand.Text())
	attributes := map[string]string{}
	if fifo {
		name += fifoSuffix
		attributes["FifoQueue"] = strconv.FormatBool(true)
	}
	out, err := client.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: &name, Attributes: attributes})
	if err != nil {
		return "", fmt.Errorf("create queue: %w", err)
	}
	return aws.ToString(out.QueueUrl), nil
}

// deleteQueue has its own time limit, so that it works after the program was told to stop.
func deleteQueue(client *sqs.Client, url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: &url}); err != nil {
		return fmt.Errorf("delete queue %s: %w", url, err)
	}
	return nil
}
