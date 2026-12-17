package jobs

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/kkz6/launch-go/internal/modules/server/models"

	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

func provisionTaskID(prefix, serverID string, attempt []int64) (string, int64) {
	if len(attempt) == 0 || attempt[0] == 0 {
		return pkgjobs.Dedup(prefix, serverID), 0
	}
	return pkgjobs.Dedup(prefix, serverID, strconv.FormatInt(attempt[0], 10)), attempt[0]
}

var errProvisionDeliveryEnded = errors.New("provisioning delivery has ended")

func dispatchProvisioningTask(ctx context.Context, client *queue.Client, taskID string, build func() (*asynq.Task, error)) error {
	if client == nil {
		return errors.New("provisioning queue is unavailable")
	}
	task, err := build()
	if err != nil {
		return err
	}
	_, err = client.EnqueueContext(ctx, task, asynq.Queue(queue.QueueDefault))
	if !errors.Is(err, asynq.ErrTaskIDConflict) {
		return err
	}
	info, err := client.Inspector().GetTaskInfo(queue.QueueDefault, taskID)
	if err != nil {
		return fmt.Errorf("check existing provisioning task: %w", err)
	}
	if actionableProvisioningTask(info.State) {
		return nil
	}
	if info.State == asynq.TaskStateArchived || info.State == asynq.TaskStateCompleted {
		return fmt.Errorf("provisioning task %s is %s: %w", taskID, info.State, errProvisionDeliveryEnded)
	}
	return fmt.Errorf("provisioning task %s is %s", taskID, info.State)
}

func ProvisionAttemptHasWork(inspector *asynq.Inspector, serverID string, attempt int64) (bool, error) {
	return queuedProvisioningStep(inspector, serverID, attempt, "create_on_provider", "wait_connect", "provision")
}

func queuedProvisioningStep(inspector *asynq.Inspector, serverID string, attempt int64, stages ...string) (bool, error) {
	if inspector == nil {
		return false, errors.New("provisioning queue inspector is unavailable")
	}
	for _, prefix := range stages {
		id, _ := provisionTaskID(prefix, serverID, []int64{attempt})
		info, err := inspector.GetTaskInfo(queue.QueueDefault, id)
		if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect provisioning task %s: %w", id, err)
		}
		if actionableProvisioningTask(info.State) {
			return true, nil
		}
	}
	return false, nil
}

func actionableProvisioningTask(state asynq.TaskState) bool {
	switch state {
	case asynq.TaskStatePending, asynq.TaskStateActive, asynq.TaskStateScheduled, asynq.TaskStateRetry:
		return true
	default:
		return false
	}
}

func withProvisioningLock(query *gorm.DB, fn func(*gorm.DB, *models.Server) error) error {
	return query.Transaction(func(tx *gorm.DB) error {
		var server models.Server
		err := tx.Session(&gorm.Session{}).Clauses(clause.Locking{Strength: "UPDATE"}).First(&server).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return fn(tx, &server)
	})
}
