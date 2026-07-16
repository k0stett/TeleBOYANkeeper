package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	// ErrQueueEmpty indicates that TakeDM reached its timeout.
	ErrQueueEmpty = errors.New("DM queue is empty")
	// ErrJobNotPending indicates a stale lease or a duplicate terminal action.
	ErrJobNotPending = errors.New("DM job is not pending")
)

type DMSource string

const (
	DMSourceChannelDirectMessages DMSource = "channel_direct_messages"
	DMSourceOwnerPrivateChat      DMSource = "owner_private_chat"
)

// DMJob is one image-bearing request from Channel Direct Messages or the
// allowlisted owner's private bot chat. Exactly one input is present: either a
// Bot API FileID or a normalized public Telegram post reference. The
// unexported raw field is a durable lease token populated by TakeDM and used by
// Ack/Retry/DeadLetter.
type DMJob struct {
	JobID               string   `json:"job_id"`
	UpdateID            int64    `json:"update_id"`
	Source              DMSource `json:"source,omitempty"`
	SenderUserID        int64    `json:"sender_user_id,omitempty"`
	ChatID              int64    `json:"chat_id"`
	MessageID           int64    `json:"message_id"`
	TopicID             int64    `json:"topic_id,omitempty"`
	MessageThreadID     int64    `json:"message_thread_id,omitempty"`
	FileID              string   `json:"file_id,omitempty"`
	FileUniqueID        string   `json:"file_unique_id,omitempty"`
	MIMEType            string   `json:"mime_type,omitempty"`
	MediaGroupID        string   `json:"media_group_id,omitempty"`
	PublicPostUsername  string   `json:"public_post_username,omitempty"`
	PublicPostMessageID int64    `json:"public_post_message_id,omitempty"`
	Attempts            int      `json:"attempts"`

	raw string
}

type dmEnvelope struct {
	JobID string `json:"key"`
	Job   DMJob  `json:"job"`
}

func normalizeDMJob(job DMJob) (DMJob, error) {
	if job.JobID == "" {
		switch {
		case job.UpdateID != 0:
			job.JobID = "update:" + strconv.FormatInt(job.UpdateID, 10)
		case job.ChatID != 0 && job.MessageID != 0:
			job.JobID = "message:" + strconv.FormatInt(job.ChatID, 10) + ":" + strconv.FormatInt(job.MessageID, 10)
		default:
			return DMJob{}, errors.New("DM job needs job_id, update_id, or chat_id plus message_id")
		}
	}
	if strings.ContainsAny(job.JobID, "\r\n") {
		return DMJob{}, errors.New("DM job ID contains a newline")
	}
	if job.Attempts < 0 {
		return DMJob{}, errors.New("DM job attempts cannot be negative")
	}
	publicPostSet := job.PublicPostUsername != "" || job.PublicPostMessageID != 0
	if publicPostSet && (job.PublicPostUsername == "" || job.PublicPostMessageID <= 0) {
		return DMJob{}, errors.New("DM job has an incomplete public-post reference")
	}
	if (job.FileID != "") == publicPostSet {
		return DMJob{}, errors.New("DM job must have exactly one image input")
	}
	return job, nil
}

func encodeDMJob(job DMJob) (string, error) {
	job.raw = ""
	envelope := dmEnvelope{JobID: job.JobID, Job: job}
	b, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("marshal DM job: %w", err)
	}
	return string(b), nil
}

func decodeDMJob(raw string) (*DMJob, error) {
	var envelope dmEnvelope
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return nil, fmt.Errorf("decode DM job: %w", err)
	}
	if envelope.JobID == "" || envelope.Job.JobID != envelope.JobID {
		return nil, errors.New("decode DM job: inconsistent or empty job ID")
	}
	envelope.Job.raw = raw
	return &envelope.Job, nil
}

type DMState string

const (
	DMQueued     DMState = "queued"
	DMProcessing DMState = "processing"
	DMCompleted  DMState = "completed"
	DMRetrying   DMState = "retrying"
	DMDead       DMState = "dead_letter"
)

type DMStatus struct {
	State     DMState `json:"state"`
	Attempts  int     `json:"attempts"`
	LastError string  `json:"last_error,omitempty"`
	UpdatedAt int64   `json:"updated_at_unix_ms"`
}

func makeDMStatus(state DMState, attempts int, lastError string) string {
	b, _ := json.Marshal(DMStatus{
		State: state, Attempts: attempts, LastError: lastError,
		UpdatedAt: time.Now().UnixMilli(),
	})
	return string(b)
}

var enqueueDMScript = redis.NewScript(`
if redis.call('SISMEMBER', KEYS[1], ARGV[1]) == 1 then
  return 0
end
redis.call('SADD', KEYS[1], ARGV[1])
redis.call('LPUSH', KEYS[2], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
return 1
`)

// EnqueueDM appends a job in strict FIFO order. JobID is the durable dedupe
// identity. The bool is false when that identity has already been seen.
func (s *Store) EnqueueDM(ctx context.Context, job DMJob) (bool, error) {
	job, err := normalizeDMJob(job)
	if err != nil {
		return false, err
	}
	raw, err := encodeDMJob(job)
	if err != nil {
		return false, err
	}
	result, err := enqueueDMScript.Run(ctx, s.client,
		[]string{s.keys.dmSeen, s.keys.dmReady, s.keys.dmStatuses},
		job.JobID, raw, makeDMStatus(DMQueued, job.Attempts, ""),
	).Int64()
	if err != nil {
		return false, fmt.Errorf("enqueue DM job %q: %w", job.JobID, err)
	}
	return result == 1, nil
}

var recoverPendingScript = redis.NewScript(`
local jobs = redis.call('LRANGE', KEYS[1], 0, -1)
for i = 1, #jobs do
  redis.call('RPUSH', KEYS[2], jobs[i])
  local ok, envelope = pcall(cjson.decode, jobs[i])
  if ok and envelope['key'] then
    local attempts = 0
    if envelope['job'] and envelope['job']['attempts'] then
      attempts = envelope['job']['attempts']
    end
    local status = cjson.encode({state='queued', attempts=attempts, updated_at_unix_ms=tonumber(ARGV[1])})
    redis.call('HSET', KEYS[3], envelope['key'], status)
  end
end
redis.call('DEL', KEYS[1])
return #jobs
`)

// RecoverPending atomically moves leases left by a crashed worker ahead of
// jobs that arrived later. Call it once before starting the single consumer.
func (s *Store) RecoverPending(ctx context.Context) (int64, error) {
	n, err := recoverPendingScript.Run(ctx, s.client,
		[]string{s.keys.dmPending, s.keys.dmReady, s.keys.dmStatuses},
		time.Now().UnixMilli(),
	).Int64()
	if err != nil {
		return 0, fmt.Errorf("recover pending DM jobs: %w", err)
	}
	return n, nil
}

// TakeDM waits for and leases the oldest ready job. A timeout of zero blocks
// indefinitely. Exactly one consumer should call TakeDM to preserve sequential
// processing semantics.
func (s *Store) TakeDM(ctx context.Context, timeout time.Duration) (*DMJob, error) {
	raw, err := s.client.BRPopLPush(ctx, s.keys.dmReady, s.keys.dmPending, timeout).Result()
	if errors.Is(err, redis.Nil) {
		return nil, ErrQueueEmpty
	}
	if err != nil {
		return nil, fmt.Errorf("take DM job: %w", err)
	}
	job, err := decodeDMJob(raw)
	if err != nil {
		return nil, err
	}
	if err := s.client.HSet(ctx, s.keys.dmStatuses, job.JobID, makeDMStatus(DMProcessing, job.Attempts, "")).Err(); err != nil {
		// The lease is already safely in pending. Returning an error causes a
		// restart/recovery rather than losing or acknowledging it.
		return nil, fmt.Errorf("mark DM job %q processing: %w", job.JobID, err)
	}
	return job, nil
}

var finishDMScript = redis.NewScript(`
local removed = redis.call('LREM', KEYS[1], 1, ARGV[1])
if removed == 0 then
  return 0
end
redis.call('HSET', KEYS[2], ARGV[2], ARGV[3])
return 1
`)

func pendingRaw(job *DMJob) (string, error) {
	if job == nil {
		return "", errors.New("DM job is nil")
	}
	if job.raw != "" {
		return job.raw, nil
	}
	return encodeDMJob(*job)
}

func (s *Store) AckDM(ctx context.Context, job *DMJob) error {
	raw, err := pendingRaw(job)
	if err != nil {
		return err
	}
	n, err := finishDMScript.Run(ctx, s.client,
		[]string{s.keys.dmPending, s.keys.dmStatuses},
		raw, job.JobID, makeDMStatus(DMCompleted, job.Attempts, ""),
	).Int64()
	if err != nil {
		return fmt.Errorf("ack DM job %q: %w", job.JobID, err)
	}
	if n == 0 {
		return ErrJobNotPending
	}
	job.raw = ""
	return nil
}

const retryDMScriptSource = `
local removed = redis.call('LREM', KEYS[1], 1, ARGV[1])
if removed == 0 then
  return 0
end
redis.call('RPUSH', KEYS[2], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[3], ARGV[4])
return 1
`

var retryDMScript = redis.NewScript(retryDMScriptSource)

// RetryDM places a failed lease at the right/oldest end of the ready queue, so
// it is the very next item returned by BRPOPLPUSH, and increments Attempts. The
// optional reason is recorded in status for diagnostics.
func (s *Store) RetryDM(ctx context.Context, job *DMJob, reason ...string) error {
	oldRaw, err := pendingRaw(job)
	if err != nil {
		return err
	}
	retried := *job
	retried.Attempts++
	retried.raw = ""
	newRaw, err := encodeDMJob(retried)
	if err != nil {
		return err
	}
	lastError := ""
	if len(reason) != 0 {
		lastError = reason[0]
	}
	n, err := retryDMScript.Run(ctx, s.client,
		[]string{s.keys.dmPending, s.keys.dmReady, s.keys.dmStatuses},
		oldRaw, newRaw, job.JobID, makeDMStatus(DMRetrying, retried.Attempts, lastError),
	).Int64()
	if err != nil {
		return fmt.Errorf("retry DM job %q: %w", job.JobID, err)
	}
	if n == 0 {
		return ErrJobNotPending
	}
	job.Attempts = retried.Attempts
	job.raw = ""
	return nil
}

var deadLetterDMScript = redis.NewScript(`
local removed = redis.call('LREM', KEYS[1], 1, ARGV[1])
if removed == 0 then
  return 0
end
redis.call('LPUSH', KEYS[2], ARGV[1])
redis.call('HSET', KEYS[3], ARGV[2], ARGV[3])
return 1
`)

// DeadLetter atomically moves a pending lease into the dead-letter list. The
// optional reason is retained in its status record.
func (s *Store) DeadLetter(ctx context.Context, job *DMJob, reason ...string) error {
	raw, err := pendingRaw(job)
	if err != nil {
		return err
	}
	lastError := ""
	if len(reason) != 0 {
		lastError = reason[0]
	}
	n, err := deadLetterDMScript.Run(ctx, s.client,
		[]string{s.keys.dmPending, s.keys.dmDead, s.keys.dmStatuses},
		raw, job.JobID, makeDMStatus(DMDead, job.Attempts, lastError),
	).Int64()
	if err != nil {
		return fmt.Errorf("dead-letter DM job %q: %w", job.JobID, err)
	}
	if n == 0 {
		return ErrJobNotPending
	}
	job.raw = ""
	return nil
}

func (s *Store) GetDMStatus(ctx context.Context, jobID string) (DMStatus, bool, error) {
	v, err := s.client.HGet(ctx, s.keys.dmStatuses, jobID).Result()
	if errors.Is(err, redis.Nil) {
		return DMStatus{}, false, nil
	}
	if err != nil {
		return DMStatus{}, false, fmt.Errorf("get DM job %q status: %w", jobID, err)
	}
	var status DMStatus
	if err := json.Unmarshal([]byte(v), &status); err != nil {
		return DMStatus{}, false, fmt.Errorf("decode DM job %q status: %w", jobID, err)
	}
	return status, true, nil
}

type DMQueueStats struct {
	Ready      int64
	Pending    int64
	DeadLetter int64
}

func (s *Store) DMQueueStats(ctx context.Context) (DMQueueStats, error) {
	pipe := s.client.Pipeline()
	ready := pipe.LLen(ctx, s.keys.dmReady)
	pending := pipe.LLen(ctx, s.keys.dmPending)
	dead := pipe.LLen(ctx, s.keys.dmDead)
	if _, err := pipe.Exec(ctx); err != nil {
		return DMQueueStats{}, fmt.Errorf("get DM queue stats: %w", err)
	}
	return DMQueueStats{Ready: ready.Val(), Pending: pending.Val(), DeadLetter: dead.Val()}, nil
}
