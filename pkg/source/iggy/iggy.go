package iggy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/apache/iggy/foreign/go/client"
	"github.com/apache/iggy/foreign/go/client/reader"
	"github.com/apache/iggy/foreign/go/client/tcp"
	iggcon "github.com/apache/iggy/foreign/go/contracts"
	ierror "github.com/apache/iggy/foreign/go/errors"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

type Source struct {
	client            iggcon.Client
	stream            iggcon.Identifier
	streamName, group string
	reader            *reader.PartitionReader
}

func (*Source) Schemes() []string                                    { return []string{"iggy"} }
func (*Source) HandlesIncrementality() bool                          { return false }
func (*Source) SupportsStreaming() bool                              { return true }
func (*Source) DefaultStreamingStrategy() config.IncrementalStrategy { return config.StrategyMerge }

func (s *Source) Connect(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "iggy" || u.Hostname() == "" || u.Port() == "" || u.User.Username() == "" || u.Query().Get("stream") == "" {
		return errors.New("expected iggy://user:password@host:port?stream=name")
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return errors.New("iggy: missing password")
	}
	s.streamName = u.Query().Get("stream")
	s.stream, err = iggcon.NewIdentifier(s.streamName)
	if err != nil {
		return fmt.Errorf("iggy: invalid stream: %w", err)
	}
	s.group = u.Query().Get("group_id")
	if s.group == "" {
		s.group = "ingestr"
	}
	options, err := tlsOptions(u.Query())
	if err != nil {
		return err
	}
	options = append(options,
		tcp.WithServerAddress(u.Host),
		tcp.WithAutoLogin(tcp.NewUsernamePasswordCredentials(u.User.Username(), password)),
	)
	c, err := client.NewIggyClient(client.WithTcp(options...))
	if err != nil {
		return fmt.Errorf("iggy: create client: %w", err)
	}
	if err = c.Connect(ctx); err != nil {
		_ = c.Close()
		return fmt.Errorf("iggy: connect: %w", err)
	}
	s.client = c
	return nil
}

func tlsOptions(query url.Values) ([]tcp.Option, error) {
	domain, caFile := query.Get("tls_domain"), query.Get("tls_ca_file")
	switch query.Get("tls") {
	case "true":
		return []tcp.Option{tcp.WithTLS(tcp.WithTLSDomain(domain), tcp.WithTLSCAFile(caFile))}, nil
	case "", "false":
		if domain != "" || caFile != "" {
			return nil, errors.New("iggy: tls_domain and tls_ca_file require tls=true")
		}
		return nil, nil
	default:
		return nil, errors.New("iggy: tls must be true or false")
	}
}

func (s *Source) Close(ctx context.Context) error {
	var err error
	if s.reader != nil {
		err = s.reader.Close(ctx)
	}
	if s.client != nil {
		err = errors.Join(err, s.client.Close())
	}
	return err
}

func (s *Source) GetTable(_ context.Context, req source.TableRequest) (source.SourceTable, error) {
	topic, err := iggcon.NewIdentifier(req.Name)
	if err != nil {
		return nil, fmt.Errorf("iggy: invalid topic: %w", err)
	}
	id := "iggy_msg_id"
	if req.Streaming {
		id = "msg_id"
		if len(req.PrimaryKeys) == 0 {
			req.PrimaryKeys = []string{id}
		}
	}
	if req.Strategy == "" {
		req.Strategy = config.StrategyReplace
		if req.Streaming {
			req.Strategy = config.StrategyMerge
		}
	}
	cols := []schema.Column{
		{Name: id, DataType: schema.TypeString, IsPrimaryKey: req.Streaming},
		{Name: "data", DataType: schema.TypeJSON, Nullable: true},
		{Name: "iggy", DataType: schema.TypeJSON},
	}
	return &source.DynamicSourceTable{
		TableName:           req.Name,
		TableStrategy:       req.Strategy,
		TablePrimaryKeys:    req.PrimaryKeys,
		TableIncrementalKey: req.IncrementalKey,
		KnownSchema:         true,
		SchemaFn: func(context.Context) (*schema.TableSchema, error) {
			return &schema.TableSchema{Name: req.Name, Columns: cols, PrimaryKeys: req.PrimaryKeys}, nil
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			r := topicRead{s: s, topic: topic, name: req.Name, opts: opts, cols: cols, out: make(chan source.RecordBatchResult)}
			var run func(context.Context) error
			if req.Streaming {
				if err := s.join(ctx, topic); err != nil {
					return nil, err
				}
				run = r.stream
			} else {
				details, err := s.client.GetTopic(ctx, s.stream, topic)
				if err != nil {
					return nil, fmt.Errorf("iggy: get topic: %w", err)
				}
				run = func(ctx context.Context) error { return r.batch(ctx, details.Partitions) }
			}
			go func() {
				defer close(r.out)
				if err := run(ctx); err != nil && ctx.Err() == nil {
					select {
					case r.out <- source.RecordBatchResult{Err: err}:
					case <-ctx.Done():
					}
				}
			}()
			return r.out, nil
		},
	}, nil
}

type topicRead struct {
	s     *Source
	topic iggcon.Identifier
	name  string
	opts  source.ReadOptions
	cols  []schema.Column
	out   chan source.RecordBatchResult
}

func (r *topicRead) batch(ctx context.Context, partitions []iggcon.PartitionContract) error {
	remaining := r.opts.Limit
	for _, p := range partitions {
		if p.MessagesCount == 0 {
			continue
		}
		cursor := iggcon.FirstPollingStrategy().WithContext(p.Context)
		for {
			page, err := r.s.client.PollMessages(ctx, r.s.stream, r.topic, p.Id, iggcon.DefaultConsumer(), cursor, iggcon.DefaultPollOptions())
			if err != nil {
				return fmt.Errorf("iggy: poll partition %d: %w", p.Id, err)
			}
			if len(page.Messages) == 0 {
				return fmt.Errorf("iggy: partition %d ended before offset %d", p.Id, p.CurrentOffset)
			}
			rows := make([]map[string]any, 0, len(page.Messages))
			for _, m := range page.Messages {
				if m.Header.Offset > p.CurrentOffset {
					break
				}
				ts := time.UnixMicro(int64(m.Header.Timestamp))
				if (r.opts.IntervalStart != nil && ts.Before(*r.opts.IntervalStart)) || (r.opts.IntervalEnd != nil && ts.After(*r.opts.IntervalEnd)) {
					continue
				}
				rows = append(rows, r.row(page, m))
				if remaining > 0 {
					remaining--
					if remaining == 0 {
						return r.emit(ctx, rows, nil)
					}
				}
			}
			if err := r.emit(ctx, rows, nil); err != nil {
				return err
			}
			if page.Messages[len(page.Messages)-1].Header.Offset >= p.CurrentOffset {
				break
			}
			cursor, _ = page.Continuation()
		}
	}
	return nil
}

func (s *Source) join(ctx context.Context, topic iggcon.Identifier) error {
	group, err := iggcon.NewIdentifier(s.group)
	if err != nil {
		return fmt.Errorf("iggy: invalid group: %w", err)
	}
	_, err = s.client.GetConsumerGroup(ctx, s.stream, topic, group)
	if errors.Is(err, ierror.ErrConsumerGroupNameNotFound) || errors.Is(err, ierror.ErrConsumerGroupIdNotFound) {
		_, err = s.client.CreateConsumerGroup(ctx, s.stream, topic, s.group)
	}
	if err != nil && !errors.Is(err, ierror.ErrConsumerGroupNameAlreadyExists) {
		return fmt.Errorf("iggy: prepare group: %w", err)
	}
	s.reader, err = reader.NewPartitionReader(ctx, s.client, s.stream, topic, iggcon.NewGroupConsumer(group))
	if err != nil {
		return fmt.Errorf("iggy: join group: %w", err)
	}
	return nil
}

type offsets map[uint32]iggcon.Checkpoint

func (r *topicRead) stream(ctx context.Context) error {
	latest := offsets{}
	for {
		page, err := r.s.reader.Next(ctx)
		if err != nil {
			return fmt.Errorf("iggy: read group: %w", err)
		}
		rows := make([]map[string]any, 0, len(page.Messages))
		for _, m := range page.Messages {
			rows = append(rows, r.row(page, m))
		}
		latest[page.PartitionId], _ = page.Checkpoint()
		// The pipeline retains only the last token in each flush.
		if err := r.emit(ctx, rows, maps.Clone(latest)); err != nil {
			return err
		}
	}
}

func (s *Source) CommitStream(ctx context.Context, token any) error {
	positions, ok := token.(offsets)
	if !ok {
		return fmt.Errorf("iggy: invalid commit token %T", token)
	}
	for p, c := range positions {
		if err := s.reader.Commit(ctx, c); err != nil {
			// A rebalance can revoke a partition between delivery and flush.
			// Its new owner resumes from the last durable offset.
			if errors.Is(err, ierror.ErrConsumerGroupPartitionNotOwned) ||
				(errors.Is(err, ierror.ErrInvalidCommand) && !slices.Contains(s.reader.Partitions(), p)) {
				continue
			}
			return fmt.Errorf("iggy: commit partition %d: %w", p, err)
		}
	}
	return nil
}

func (r *topicRead) emit(ctx context.Context, rows []map[string]any, token any) error {
	if len(rows) == 0 {
		return nil
	}
	rec, err := arrowconv.ItemsToArrowRecordWithSchema(rows, r.cols, r.opts.ExcludeColumns)
	if err != nil {
		return fmt.Errorf("iggy: convert messages: %w", err)
	}
	select {
	case r.out <- source.RecordBatchResult{Batch: rec, CommitToken: token}:
		return nil
	case <-ctx.Done():
		rec.Release()
		return ctx.Err()
	}
}

func (r *topicRead) row(page *iggcon.PolledMessage, m iggcon.IggyMessage) map[string]any {
	payload, encoding := encodePayload(m.Payload)
	id := fmt.Sprintf("%s:%s:%d:%d:%d", r.s.streamName, r.name, page.PartitionId, page.Context.Incarnation, m.Header.Offset)
	return map[string]any{
		r.cols[0].Name: id,
		"data":         payload,
		"iggy": map[string]any{
			"stream":           r.s.streamName,
			"topic":            r.name,
			"partition":        page.PartitionId,
			"offset":           m.Header.Offset,
			"timestamp":        m.Header.Timestamp,
			"origin_timestamp": m.Header.OriginTimestamp,
			"id":               fmt.Sprintf("%x", m.Header.Id),
			"headers":          m.UserHeaders,
			"encoding":         encoding,
		},
	}
}

func encodePayload(b []byte) (string, string) {
	if !utf8.Valid(b) {
		return `"` + base64.StdEncoding.EncodeToString(b) + `"`, "base64"
	}
	if json.Valid(b) {
		return string(b), "json"
	}
	quoted, _ := json.Marshal(string(b))
	return string(quoted), "text"
}
