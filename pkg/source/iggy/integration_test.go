//go:build integration

package iggy

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	iggcon "github.com/apache/iggy/foreign/go/contracts"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestLive(t *testing.T) {
	uri := os.Getenv("IGGY_TEST_URI")
	if uri == "" {
		t.Skip("set IGGY_TEST_URI to a test broker URI without query parameters")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	name := fmt.Sprintf("ingestr%d", time.Now().UnixNano())
	connect := func() *Source {
		s := &Source{}
		require.NoError(t, s.Connect(ctx, uri+"?stream="+name))
		return s
	}
	producer := connect()
	defer func() { require.NoError(t, producer.Close(ctx)) }()
	_, err := producer.client.CreateStream(ctx, name, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, producer.client.DeleteStream(ctx, producer.stream)) }()
	n := uint32(2)
	_, err = producer.client.CreateTopic(ctx, producer.stream, "orders", &iggcon.TopicOptions{PartitionsCount: &n})
	require.NoError(t, err)
	topic, err := iggcon.NewIdentifier("orders")
	require.NoError(t, err)
	send := func(p uint32) {
		m, err := iggcon.NewIggyMessage([]byte(`{"order":1}`))
		require.NoError(t, err)
		_, err = producer.client.SendMessages(ctx, producer.stream, topic, iggcon.PartitionId(p), []iggcon.IggyMessage{m})
		require.NoError(t, err)
	}
	send(0)
	send(1)
	table, err := producer.GetTable(ctx, source.TableRequest{Name: "orders"})
	require.NoError(t, err)
	read := func(opts source.ReadOptions) <-chan source.RecordBatchResult {
		out, err := table.Read(ctx, opts)
		require.NoError(t, err)
		return out
	}
	count := func(out <-chan source.RecordBatchResult) int64 {
		var total int64
		for result := range out {
			require.NoError(t, result.Err)
			total += result.Batch.NumRows()
			result.Batch.Release()
		}
		return total
	}
	out := read(source.ReadOptions{})
	cutoff := time.Now()
	time.Sleep(10 * time.Millisecond)
	send(1)
	require.EqualValues(t, 2, count(out))
	require.EqualValues(t, 2, count(read(source.ReadOptions{IntervalEnd: &cutoff})))
	require.EqualValues(t, 1, count(read(source.ReadOptions{IntervalStart: &cutoff})))
	epoch, future := time.Unix(-1, 0), time.Now().Add(time.Hour)
	require.EqualValues(t, 3, count(read(source.ReadOptions{IntervalStart: &epoch})))
	require.Zero(t, count(read(source.ReadOptions{IntervalStart: &future})))
	consume := func(want int64, commit bool) {
		s := connect()
		defer func() { require.NoError(t, s.Close(ctx)) }()
		streamCtx, stop := context.WithCancel(ctx)
		defer stop()
		stream, err := s.GetTable(ctx, source.TableRequest{Name: "orders", Streaming: true})
		require.NoError(t, err)
		results, err := stream.Read(streamCtx, source.ReadOptions{})
		require.NoError(t, err)
		var total int64
		for result := range results {
			require.NoError(t, result.Err)
			total += result.Batch.NumRows()
			result.Batch.Release()
			if total >= want {
				if commit {
					require.NoError(t, s.CommitStream(ctx, result.CommitToken))
				}
				stop()
			}
		}
		require.Equal(t, want, total)
	}
	consume(3, false)
	consume(3, true)
	send(0)
	consume(1, true)

	t.Run("rebalance before flush", func(t *testing.T) {
		first, second := connect(), connect()
		defer func() { require.NoError(t, first.Close(ctx)) }()
		defer func() { require.NoError(t, second.Close(ctx)) }()
		first.group, second.group = "rebalance", "rebalance"
		require.NoError(t, first.join(ctx, topic))
		pending := offsets{}
		for len(pending) < 2 {
			page, err := first.reader.Next(ctx)
			require.NoError(t, err)
			pending[page.PartitionId], _ = page.Checkpoint()
		}
		require.NoError(t, second.join(ctx, topic))
		require.Eventually(t, func() bool { return len(first.reader.Partitions()) == 1 }, 10*time.Second, 100*time.Millisecond)
		require.NoError(t, first.CommitStream(ctx, pending))
		page, err := second.reader.Next(ctx)
		require.NoError(t, err)
		require.NotContains(t, first.reader.Partitions(), page.PartitionId)
		require.Zero(t, page.Messages[0].Header.Offset)
	})
}
