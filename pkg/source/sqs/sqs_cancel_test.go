package sqs

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/bruin-data/ingestr/pkg/source"
)

type sqsTestTransport func(*http.Request) (*http.Response, error)

func (f sqsTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func sqsTestResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/x-amz-json-1.0"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestReadCancellation(t *testing.T) {
	for _, mode := range []string{"blocked send", "partial batch", "partial batch with space"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				pageSize := 2
				fullBatches := 8
				switch mode {
				case "blocked send":
					pageSize = 1
				case "partial batch with space":
					fullBatches = 0
				}

				var receives, deletes atomic.Int32
				transport := sqsTestTransport(func(r *http.Request) (*http.Response, error) {
					switch r.Header.Get("X-Amz-Target") {
					case "AmazonSQS.ReceiveMessage":
						n := int(receives.Add(1))
						message := func(id string) string {
							return fmt.Sprintf("{\"MessageId\":%q,\"ReceiptHandle\":%q,\"Body\":\"hello\"}", id, id)
						}
						if n <= fullBatches {
							body := message(fmt.Sprintf("a%d", n))
							if pageSize == 2 {
								body += "," + message(fmt.Sprintf("b%d", n))
							}
							return sqsTestResponse(fmt.Sprintf("{\"Messages\":[%s]}", body)), nil
						}
						if n == fullBatches+1 {
							return sqsTestResponse(fmt.Sprintf("{\"Messages\":[%s]}", message("last"))), nil
						}
						<-ctx.Done()
						return nil, ctx.Err()
					case "AmazonSQS.DeleteMessageBatch":
						if err := r.Context().Err(); err != nil {
							return nil, err
						}
						deletes.Add(1)
						return sqsTestResponse("{\"Successful\":[],\"Failed\":[]}"), nil
					default:
						return nil, fmt.Errorf("unexpected operation: %s", r.Header.Get("X-Amz-Target"))
					}
				})

				src := NewSQSSource()
				src.client = awssqs.NewFromConfig(aws.Config{
					Region:      "us-east-1",
					Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
					HTTPClient:  &http.Client{Transport: transport},
					Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
				})

				results, err := src.read(ctx, "orders", "http://sqs.test/orders", source.ReadOptions{PageSize: pageSize})
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if len(results) != fullBatches {
					// Move on only after draining so a failed test does not leave
					// the reader blocked.
					t.Errorf("expected %d buffered results, got %d", fullBatches, len(results))
				}
				cancel()
				synctest.Wait()

				var batches int
				for res := range results {
					if res.Batch != nil {
						batches++
						res.Batch.Release()
					}
				}
				want := fullBatches
				if mode == "partial batch with space" {
					want = 1
				}
				if batches != want {
					t.Errorf("expected %d delivered batches, got %d", want, batches)
				}
				if int(deletes.Load()) != fullBatches {
					t.Errorf("expected %d deletions for delivered batches, got %d", fullBatches, deletes.Load())
				}
			})
		})
	}
}
