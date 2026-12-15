package datastore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/brave/go-sync/schema/protobuf/sync_pb"
)

const (
	maxBatchGetItemSize              = 100 // Limited by AWS.
	maxTransactDeleteItemSize        = 100 // Limited by AWS.
	clientTagItemPrefix              = "Client#"
	serverTagItemPrefix              = "Server#"
	conditionalCheckFailed           = "ConditionalCheckFailed"
	disabledChainID                  = "disabled_chain"
	reasonDeleted                    = "deleted"
	HistoryTypeID                int = 963985
	HistoryDeleteDirectiveTypeID int = 150251
	ContactInfoTypeID            int = 1034378
	// HistoryExpirationIntervalSecs is the expiration time for history and
	// history delete directive entities in seconds.
	HistoryExpirationIntervalSecs = 14 * 24 * 60 * 60 // 14 days
)

// SyncEntity is used to marshal and unmarshal sync items in dynamoDB.
type SyncEntity struct {
	ClientID               string
	ID                     string
	ParentID               *string `dynamodbav:",omitempty"`
	Version                *int64
	Mtime                  *int64
	Ctime                  *int64
	Name                   *string `dynamodbav:",omitempty"`
	NonUniqueName          *string `dynamodbav:",omitempty"`
	ServerDefinedUniqueTag *string `dynamodbav:",omitempty"`
	Deleted                *bool
	OriginatorCacheGUID    *string `dynamodbav:",omitempty"`
	OriginatorClientItemID *string `dynamodbav:",omitempty"`
	Specifics              []byte
	DataType               *int
	Folder                 *bool
	ClientDefinedUniqueTag *string `dynamodbav:",omitempty"`
	UniquePosition         []byte  `dynamodbav:",omitempty"`
	DataTypeMtime          *string
	ExpirationTime         *int64
}

// SyncEntityByClientIDID implements sort.Interface for []SyncEntity based on
// the string concatenation of ClientID and ID fields.
type SyncEntityByClientIDID []SyncEntity

func (a SyncEntityByClientIDID) Len() int      { return len(a) }
func (a SyncEntityByClientIDID) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a SyncEntityByClientIDID) Less(i, j int) bool {
	return a[i].ClientID+a[i].ID < a[j].ClientID+a[j].ID
}

// SyncEntityByMtime implements sort.Interface for []SyncEntity based on Mtime.
type SyncEntityByMtime []SyncEntity

func (a SyncEntityByMtime) Len() int      { return len(a) }
func (a SyncEntityByMtime) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a SyncEntityByMtime) Less(i, j int) bool {
	return *a[i].Mtime < *a[j].Mtime
}

// DisabledMarkerItem is used to mark sync chain as deleted in Dynamodb
type DisabledMarkerItem struct {
	ClientID string
	ID       string
	Reason   string
	Mtime    *int64
	Ctime    *int64
}

// DisabledMarkerItemQuery is used to query for disabled marker item in
// DynamoDB
type DisabledMarkerItemQuery struct {
	ClientID string
	ID       string
}

// ServerClientUniqueTagItem is used to marshal and unmarshal tag items in
// dynamoDB.
type ServerClientUniqueTagItem struct {
	ClientID string // Hash key
	ID       string // Range key
	Mtime    *int64
	Ctime    *int64
}

// ServerClientUniqueTagItemQuery is used to query for unique tag items in
// dynamoDB.
type ServerClientUniqueTagItemQuery struct {
	ClientID string // Hash key
	ID       string // Range key
}

// TagItemByClientIDID implements sort.Interface for []ServerClientUniqueTagItem
// based on the string concatenation of ClientID and ID fields.
type TagItemByClientIDID []ServerClientUniqueTagItem

func (a TagItemByClientIDID) Len() int      { return len(a) }
func (a TagItemByClientIDID) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a TagItemByClientIDID) Less(i, j int) bool {
	return a[i].ClientID+a[i].ID < a[j].ClientID+a[j].ID
}

// getTagPrefix is a helper method to give the proper prefix for unique tag
func getTagPrefix(isServer bool) string {
	if isServer {
		return serverTagItemPrefix
	}
	return clientTagItemPrefix
}

// NewServerClientUniqueTagItem creates a tag item which is used to ensure the
// uniqueness of server-defined or client-defined unique tags for a client.
func NewServerClientUniqueTagItem(clientID string, tag string, isServer bool) *ServerClientUniqueTagItem {
	prefix := getTagPrefix(isServer)
	now := aws.Int64(time.Now().UnixMilli())

	return &ServerClientUniqueTagItem{
		ClientID: clientID,
		ID:       prefix + tag,
		Mtime:    now,
		Ctime:    now,
	}
}

// NewServerClientUniqueTagItemQuery creates a tag item query which is used to
// determine whether a sync entity has a unique tag item or not
func NewServerClientUniqueTagItemQuery(clientID string, tag string, isServer bool) *ServerClientUniqueTagItemQuery {
	prefix := getTagPrefix(isServer)

	return &ServerClientUniqueTagItemQuery{
		ClientID: clientID,
		ID:       prefix + tag,
	}
}

// InsertSyncEntity inserts a new sync entity into dynamoDB.
// If ClientDefinedUniqueTag is not null, we will use a write transaction to
// write a sync item along with a tag item to ensure the uniqueness of the
// client tag. Otherwise, only a sync item is written into DB without using
// transactions.
func (dynamo *Dynamo) InsertSyncEntity(ctx context.Context, entity *SyncEntity) (bool, error) {
	// Create a condition for inserting new items only.
	cond := expression.AttributeNotExists(expression.Name(pk))
	expr, err := expression.NewBuilder().WithCondition(cond).Build()
	if err != nil {
		return false, fmt.Errorf("error building expression to insert sync entity: %w", err)
	}

	// Write tag item for all data types, except for
	// the history type, which does not use tag items.
	if entity.ClientDefinedUniqueTag != nil && *entity.DataType != HistoryTypeID {
		return dynamo.insertSyncEntityWithClientTag(ctx, entity, expr)
	}

	// Normal sync item
	av, err := attributevalue.MarshalMap(*entity)
	if err != nil {
		return false, fmt.Errorf("error marshalling sync item to insert sync entity: %w", err)
	}
	input := &dynamodb.PutItemInput{
		Item:                      av,
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		ConditionExpression:       expr.Condition(),
		TableName:                 aws.String(Table),
	}
	_, err = dynamo.PutItem(ctx, input)
	if err != nil {
		return false, fmt.Errorf("error calling PutItem to insert sync item: %w", err)
	}
	return false, nil
}

func (dynamo *Dynamo) insertSyncEntityWithClientTag(
	ctx context.Context,
	entity *SyncEntity,
	expr expression.Expression,
) (bool, error) {
	item := NewServerClientUniqueTagItem(entity.ClientID, *entity.ClientDefinedUniqueTag, false)
	av, err := attributevalue.MarshalMap(*item)
	if err != nil {
		return false, fmt.Errorf("error marshalling unique tag item to insert sync entity: %w", err)
	}
	tagItem := types.TransactWriteItem{
		Put: &types.Put{
			Item:                      av,
			ExpressionAttributeNames:  expr.Names(),
			ExpressionAttributeValues: expr.Values(),
			ConditionExpression:       expr.Condition(),
			TableName:                 aws.String(Table),
		},
	}

	av, err = attributevalue.MarshalMap(*entity)
	if err != nil {
		return false, fmt.Errorf("error marshalling sync item to insert sync entity: %w", err)
	}
	syncItem := types.TransactWriteItem{
		Put: &types.Put{
			Item:                      av,
			ExpressionAttributeNames:  expr.Names(),
			ExpressionAttributeValues: expr.Values(),
			ConditionExpression:       expr.Condition(),
			TableName:                 aws.String(Table),
		},
	}

	_, err = dynamo.TransactWriteItems(ctx,
		&dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{tagItem, syncItem}})
	if err != nil && isTransactConditionalCheckFailed(err) {
		return true, fmt.Errorf("error inserting sync item with client tag: %w", err)
	}
	if err != nil {
		return false, fmt.Errorf(
			"error writing tag item and sync item in a transaction to insert sync entity: %w",
			err,
		)
	}
	return false, nil
}

func isTransactConditionalCheckFailed(err error) bool {
	var canceledException *types.TransactionCanceledException
	if !errors.As(err, &canceledException) {
		return false
	}
	for _, reason := range canceledException.CancellationReasons {
		if reason.Code != nil && *reason.Code == conditionalCheckFailed {
			return true
		}
	}
	return false
}

// HasServerDefinedUniqueTag check the tag item to see if there is already a
// tag item exists with the tag value for a specific client.
func (dynamo *Dynamo) HasServerDefinedUniqueTag(ctx context.Context, clientID string, tag string) (bool, error) {
	tagItem := NewServerClientUniqueTagItemQuery(clientID, tag, true)
	key, err := attributevalue.MarshalMap(tagItem)
	if err != nil {
		return false, fmt.Errorf("error marshalling key to check if server tag existed: %w", err)
	}

	input := &dynamodb.GetItemInput{
		Key:                  key,
		ProjectionExpression: aws.String(projPk),
		TableName:            aws.String(Table),
	}

	out, err := dynamo.GetItem(ctx, input)
	if err != nil {
		return false, fmt.Errorf("error calling GetItem to check if server tag existed: %w", err)
	}

	return out.Item != nil, nil
}

func (dynamo *Dynamo) HasItem(ctx context.Context, clientID string, id string) (bool, error) {
	primaryKey := PrimaryKey{ClientID: clientID, ID: id}
	key, err := attributevalue.MarshalMap(primaryKey)

	if err != nil {
		return false, fmt.Errorf("error marshalling key to check if item existed: %w", err)
	}

	input := &dynamodb.GetItemInput{
		Key:                  key,
		ProjectionExpression: aws.String(projPk),
		TableName:            aws.String(Table),
	}

	out, err := dynamo.GetItem(ctx, input)
	if err != nil {
		return false, fmt.Errorf("error calling GetItem to check if item existed: %w", err)
	}

	return out.Item != nil, nil
}

// InsertSyncEntitiesWithServerTags is used to insert sync entities with
// server-defined unique tags. To ensure the uniqueness, for each sync entity,
// we will write a tag item and a sync item. Items for all the entities in the
// array would be written into DB in one transaction.
func (dynamo *Dynamo) InsertSyncEntitiesWithServerTags(ctx context.Context, entities []*SyncEntity) error {
	items := make([]types.TransactWriteItem, 0, len(entities)*2)
	for _, entity := range entities {
		// Create a condition for inserting new items only.
		cond := expression.AttributeNotExists(expression.Name(pk))
		expr, err := expression.NewBuilder().WithCondition(cond).Build()
		if err != nil {
			return fmt.Errorf("error building expression to insert sync entity with server tag: %w", err)
		}

		// Additional item for ensuring tag's uniqueness for a specific client.
		item := NewServerClientUniqueTagItem(entity.ClientID, *entity.ServerDefinedUniqueTag, true)
		av, err := attributevalue.MarshalMap(*item)
		if err != nil {
			return fmt.Errorf("error marshalling tag item to insert sync entity with server tag: %w", err)
		}
		tagItem := types.TransactWriteItem{
			Put: &types.Put{
				Item:                      av,
				ExpressionAttributeNames:  expr.Names(),
				ExpressionAttributeValues: expr.Values(),
				ConditionExpression:       expr.Condition(),
				TableName:                 aws.String(Table),
			},
		}

		// Normal sync item
		av, err = attributevalue.MarshalMap(*entity)
		if err != nil {
			return fmt.Errorf("error marshalling sync item to insert sync entity with server tag: %w", err)
		}
		syncItem := types.TransactWriteItem{
			Put: &types.Put{
				Item:                      av,
				ExpressionAttributeNames:  expr.Names(),
				ExpressionAttributeValues: expr.Values(),
				ConditionExpression:       expr.Condition(),
				TableName:                 aws.String(Table),
			},
		}

		items = append(items, tagItem)
		items = append(items, syncItem)
	}

	_, err := dynamo.TransactWriteItems(ctx,
		&dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil {
		return fmt.Errorf("error writing sync entities with server tags in a transaction: %w", err)
	}
	return nil
}

// DisableSyncChain marks a chain as disabled so no further updates or commits can happen
func (dynamo *Dynamo) DisableSyncChain(ctx context.Context, clientID string) error {
	now := aws.Int64(time.Now().UnixMilli())
	disabledMarker := DisabledMarkerItem{
		ClientID: clientID,
		ID:       disabledChainID,
		Reason:   reasonDeleted,
		Mtime:    now,
		Ctime:    now,
	}

	av, err := attributevalue.MarshalMap(disabledMarker)
	if err != nil {
		return fmt.Errorf("error marshalling disabled marker: %w", err)
	}

	markerInput := &dynamodb.PutItemInput{
		Item:      av,
		TableName: aws.String(Table),
	}

	_, err = dynamo.PutItem(ctx, markerInput)
	if err != nil {
		return fmt.Errorf("error calling PutItem to insert sync item: %w", err)
	}

	return nil
}

func clearServerDataQueryInput(clientID string) (*dynamodb.QueryInput, error) {
	keyCond := expression.KeyEqual(expression.Key(pk), expression.Value(clientID))
	proj := expression.NamesList(
		expression.Name(pk),
		expression.Name(sk),
		expression.Name("Mtime"),
		expression.Name("Version"),
		expression.Name("DataType"),
	)
	expr, err := expression.NewBuilder().WithKeyCondition(keyCond).WithProjection(proj).Build()
	if err != nil {
		return nil, fmt.Errorf("error building expression to clear server data: %w", err)
	}

	return &dynamodb.QueryInput{
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		KeyConditionExpression:    expr.KeyCondition(),
		ProjectionExpression:      expr.Projection(),
		TableName:                 aws.String(Table),
	}, nil
}

func transactDeleteForSyncEntity(item SyncEntity) (*types.TransactWriteItem, error) {
	if item.ID == disabledChainID {
		return nil, nil //nolint:nilnil // skip the disabled-chain marker; no delete item
	}

	del := &types.Delete{
		TableName: aws.String(Table),
		Key: map[string]types.AttributeValue{
			pk: &types.AttributeValueMemberS{Value: item.ClientID},
			sk: &types.AttributeValueMemberS{Value: item.ID},
		},
	}

	// Fail delete if race condition detected (modified time has changed).
	if item.Version != nil && item.Mtime != nil {
		cond := expression.Name("Mtime").Equal(expression.Value(*item.Mtime))
		condExpr, err := expression.NewBuilder().WithCondition(cond).Build()
		if err != nil {
			return nil, err
		}
		del.ConditionExpression = condExpr.Condition()
		del.ExpressionAttributeNames = condExpr.Names()
		del.ExpressionAttributeValues = condExpr.Values()
	}

	return &types.TransactWriteItem{Delete: del}, nil
}

func (dynamo *Dynamo) transactDeleteSyncEntities(
	ctx context.Context,
	clientID string,
	pageEntities []SyncEntity,
) error {
	for i := 0; i < len(pageEntities); i += maxTransactDeleteItemSize {
		j := min(i+maxTransactDeleteItemSize, len(pageEntities))
		items := make([]types.TransactWriteItem, 0, j-i)
		for _, item := range pageEntities[i:j] {
			writeItem, err := transactDeleteForSyncEntity(item)
			if err != nil {
				return fmt.Errorf("error deleting sync entities for client %s: %w", clientID, err)
			}
			if writeItem == nil {
				continue
			}
			items = append(items, *writeItem)
		}
		if len(items) == 0 {
			continue
		}
		if _, err := dynamo.TransactWriteItems(
			ctx,
			&dynamodb.TransactWriteItemsInput{TransactItems: items},
		); err != nil {
			return fmt.Errorf("error deleting sync entities for client %s: %w", clientID, err)
		}
	}
	return nil
}

// ClearServerData deletes all items for a given clientID. It uses a paginated
// Query (capped at 1MB per page by DynamoDB) and processes each page in
// transactional delete batches before fetching the next page, keeping each
// transaction comfortably under the 4MB TransactWriteItems limit. The Query
// uses a projection so the heavy Specifics blob is never fetched; only the
// attributes required to build the delete (primary key, Mtime, Version) and
// to invalidate downstream caches (DataType) are returned.
func (dynamo *Dynamo) ClearServerData(ctx context.Context, clientID string) ([]SyncEntity, error) {
	syncEntities := []SyncEntity{}
	input, err := clearServerDataQueryInput(clientID)
	if err != nil {
		return syncEntities, err
	}

	paginator := dynamodb.NewQueryPaginator(dynamo.Client, input)
	var totalCount int32
	var pageIndex int
	for paginator.HasMorePages() {
		page, pageErr := paginator.NextPage(ctx)
		if pageErr != nil {
			return syncEntities, fmt.Errorf("error querying sync entities to clear: %w", pageErr)
		}

		var pageEntities []SyncEntity
		if unmarshalErr := attributevalue.UnmarshalListOfMaps(page.Items, &pageEntities); unmarshalErr != nil {
			return syncEntities, fmt.Errorf("error unmarshalling sync entities to clear: %w", unmarshalErr)
		}
		syncEntities = append(syncEntities, pageEntities...)
		totalCount += page.Count

		log.Info().
			Str("chainID", clientID).
			Int("page", pageIndex).
			Int32("count", page.Count).
			Msg("Queried sync entities for deletion")
		pageIndex++

		if deleteErr := dynamo.transactDeleteSyncEntities(ctx, clientID, pageEntities); deleteErr != nil {
			return syncEntities, deleteErr
		}
	}

	log.Info().Str("chainID", clientID).Int32("count", totalCount).Msg("Cleared sync entities")

	return syncEntities, nil
}

// IsSyncChainDisabled checks whether a given sync chain has been deleted
func (dynamo *Dynamo) IsSyncChainDisabled(ctx context.Context, clientID string) (bool, error) {
	key, err := attributevalue.MarshalMap(DisabledMarkerItemQuery{
		ClientID: clientID,
		ID:       disabledChainID,
	})
	if err != nil {
		return false, fmt.Errorf("error marshalling key to check if server tag existed: %w", err)
	}

	input := &dynamodb.GetItemInput{
		Key:       key,
		TableName: aws.String(Table),
	}

	out, err := dynamo.GetItem(ctx, input)
	if err != nil {
		return false, fmt.Errorf("error calling GetItem to check if sync chain disabled: %w", err)
	}

	return len(out.Item) > 0, nil
}

// UpdateSyncEntity updates a sync item in dynamoDB.
func (dynamo *Dynamo) UpdateSyncEntity(ctx context.Context, entity *SyncEntity, oldVersion int64) (bool, bool, error) {
	primaryKey := PrimaryKey{ClientID: entity.ClientID, ID: entity.ID}
	key, err := attributevalue.MarshalMap(primaryKey)
	if err != nil {
		return false, false, fmt.Errorf("error marshalling key to update sync entity: %w", err)
	}

	expr, err := buildUpdateSyncEntityExpression(entity, oldVersion)
	if err != nil {
		return false, false, fmt.Errorf("error building expression to update sync entity: %w", err)
	}

	// Soft-delete a sync item with a client tag, use a transaction to delete its
	// tag item too.
	isSoftDeleteWithClientTag := entity.Deleted != nil && entity.ClientDefinedUniqueTag != nil &&
		*entity.Deleted && *entity.DataType != HistoryTypeID

	var conflict, deleted bool
	if isSoftDeleteWithClientTag {
		conflict, deleted, err = dynamo.softDeleteSyncEntityWithClientTag(ctx, entity, key, expr)
	} else {
		conflict, deleted, err = dynamo.updateSyncItem(ctx, entity, key, expr)
	}

	// Previous contact info stored in plaintext may have been purged, so
	// recreate the item rather than returning a conflict the client can't
	// resolve.
	if err == nil && conflict && *entity.DataType == ContactInfoTypeID && entity.ClientDefinedUniqueTag != nil {
		conflict, deleted, err = dynamo.recreatePurgedSyncEntity(ctx, entity, key, isSoftDeleteWithClientTag)
	}

	return conflict, deleted, err
}

func (dynamo *Dynamo) updateSyncItem(
	ctx context.Context,
	entity *SyncEntity,
	key map[string]types.AttributeValue,
	expr expression.Expression,
) (bool, bool, error) {
	input := &dynamodb.UpdateItemInput{
		Key:                       key,
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		ConditionExpression:       expr.Condition(),
		UpdateExpression:          expr.Update(),
		ReturnValues:              types.ReturnValueAllOld,
		TableName:                 aws.String(Table),
	}

	out, err := dynamo.UpdateItem(ctx, input)
	if err != nil {
		var conditionalCheckFailedException *types.ConditionalCheckFailedException
		if errors.As(err, &conditionalCheckFailedException) {
			// Return conflict if the write condition fails.
			return true, false, nil
		}
		return false, false, fmt.Errorf("error calling UpdateItem to update sync entity: %w", err)
	}

	// Unmarshal out.Attributes
	oldEntity := &SyncEntity{}
	err = attributevalue.UnmarshalMap(out.Attributes, oldEntity)
	if err != nil {
		return false, false, fmt.Errorf("error unmarshalling old sync entity: %w", err)
	}
	var deleted bool
	switch {
	case entity.Deleted == nil: // No updates on Deleted this time.
		deleted = false
	case oldEntity.Deleted == nil: // Consider it as Deleted = false.
		deleted = *entity.Deleted
	default:
		deleted = !*oldEntity.Deleted && *entity.Deleted
	}
	return false, deleted, nil
}

func buildSyncEntityUpdate(entity *SyncEntity) expression.UpdateBuilder {
	update := expression.Set(expression.Name("Version"), expression.Value(entity.Version))
	update = update.Set(expression.Name("Mtime"), expression.Value(entity.Mtime))
	update = update.Set(expression.Name("Specifics"), expression.Value(entity.Specifics))
	update = update.Set(expression.Name("DataTypeMtime"), expression.Value(entity.DataTypeMtime))

	// Update optional fields only if the value is not null.
	if entity.UniquePosition != nil {
		update = update.Set(expression.Name("UniquePosition"), expression.Value(entity.UniquePosition))
	}
	if entity.ParentID != nil {
		update = update.Set(expression.Name("ParentID"), expression.Value(entity.ParentID))
	}
	if entity.Name != nil {
		update = update.Set(expression.Name("Name"), expression.Value(entity.Name))
	}
	if entity.NonUniqueName != nil {
		update = update.Set(expression.Name("NonUniqueName"), expression.Value(entity.NonUniqueName))
	}
	if entity.Deleted != nil {
		update = update.Set(expression.Name("Deleted"), expression.Value(entity.Deleted))
	}
	if entity.Folder != nil {
		update = update.Set(expression.Name("Folder"), expression.Value(entity.Folder))
	}
	return update
}

func buildUpdateSyncEntityExpression(entity *SyncEntity, oldVersion int64) (expression.Expression, error) {
	// condition to ensure the request is update only...
	cond := expression.AttributeExists(expression.Name(pk))
	// ...and the version matches, if applicable
	if *entity.DataType != HistoryTypeID {
		cond = expression.And(cond, expression.Name("Version").Equal(expression.Value(oldVersion)))
	}
	return expression.NewBuilder().WithCondition(cond).WithUpdate(buildSyncEntityUpdate(entity)).Build()
}

func buildRecreateSyncEntityExpression(entity *SyncEntity) (expression.Expression, error) {
	update := buildSyncEntityUpdate(entity)
	// Populate attributes that a normal update leaves untouched.
	update = setIfNotNil(update, "DataType", entity.DataType)
	update = setIfNotNil(update, "Ctime", entity.Ctime)
	update = setIfNotNil(update, "ClientDefinedUniqueTag", entity.ClientDefinedUniqueTag)
	update = setIfNotNil(update, "OriginatorCacheGUID", entity.OriginatorCacheGUID)
	update = setIfNotNil(update, "OriginatorClientItemID", entity.OriginatorClientItemID)
	// Default Deleted and Folder as on insert, since update commits may omit them.
	if entity.Deleted == nil {
		update = update.Set(expression.Name("Deleted"), expression.Value(false))
	}
	if entity.Folder == nil {
		update = update.Set(expression.Name("Folder"), expression.Value(false))
	}

	cond := expression.AttributeNotExists(expression.Name(pk))
	return expression.NewBuilder().WithCondition(cond).WithUpdate(update).Build()
}

func setIfNotNil[T any](update expression.UpdateBuilder, name string, value *T) expression.UpdateBuilder {
	if value == nil {
		return update
	}
	return update.Set(expression.Name(name), expression.Value(value))
}

// recreatePurgedSyncEntity recreates a contact info sync item whose plaintext
// predecessor may have been purged. Recreation only happens if the item is
// missing and its client tag item still exists. The tag item is marked as
// recreated, so each tag can only recreate a single sync item once.
func (dynamo *Dynamo) recreatePurgedSyncEntity(
	ctx context.Context,
	entity *SyncEntity,
	key map[string]types.AttributeValue,
	isSoftDelete bool,
) (bool, bool, error) {
	expr, err := buildRecreateSyncEntityExpression(entity)
	if err != nil {
		return false, false, fmt.Errorf("error building expression to recreate sync entity: %w", err)
	}
	tagItemKey, err := attributevalue.MarshalMap(
		NewServerClientUniqueTagItemQuery(entity.ClientID, *entity.ClientDefinedUniqueTag, false))
	if err != nil {
		return false, false, fmt.Errorf("error marshalling tag item key to recreate sync entity: %w", err)
	}
	recreated := expression.Name("Recreated")
	tagCond := expression.AttributeExists(expression.Name(pk)).And(expression.AttributeNotExists(recreated))
	tagExpr, err := expression.NewBuilder().
		WithCondition(tagCond).
		WithUpdate(expression.Set(recreated, expression.Value(true))).
		Build()
	if err != nil {
		return false, false, fmt.Errorf("error building tag expression to recreate sync entity: %w", err)
	}

	updateSyncItem := types.TransactWriteItem{
		Update: &types.Update{
			Key:                       key,
			ExpressionAttributeNames:  expr.Names(),
			ExpressionAttributeValues: expr.Values(),
			ConditionExpression:       expr.Condition(),
			UpdateExpression:          expr.Update(),
			TableName:                 aws.String(Table),
		},
	}
	markTagItem := types.TransactWriteItem{
		Update: &types.Update{
			Key:                       tagItemKey,
			ExpressionAttributeNames:  tagExpr.Names(),
			ExpressionAttributeValues: tagExpr.Values(),
			ConditionExpression:       tagExpr.Condition(),
			UpdateExpression:          tagExpr.Update(),
			TableName:                 aws.String(Table),
		},
	}
	// A soft delete must remove the tag item instead, under the same condition.
	if isSoftDelete {
		var tagDeleteExpr expression.Expression
		tagDeleteExpr, err = expression.NewBuilder().WithCondition(tagCond).Build()
		if err != nil {
			return false, false, fmt.Errorf("error building tag expression to recreate sync entity: %w", err)
		}
		markTagItem = types.TransactWriteItem{
			Delete: &types.Delete{
				Key:                       tagItemKey,
				ExpressionAttributeNames:  tagDeleteExpr.Names(),
				ExpressionAttributeValues: tagDeleteExpr.Values(),
				ConditionExpression:       tagDeleteExpr.Condition(),
				TableName:                 aws.String(Table),
			},
		}
	}

	_, err = dynamo.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{updateSyncItem, markTagItem},
	})
	if err != nil && isTransactConditionalCheckFailed(err) {
		return true, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("error recreating sync item in a transaction: %w", err)
	}
	return false, isSoftDelete, nil
}

func (dynamo *Dynamo) softDeleteSyncEntityWithClientTag(
	ctx context.Context,
	entity *SyncEntity,
	key map[string]types.AttributeValue,
	expr expression.Expression,
) (bool, bool, error) {
	tagItemKey, err := attributevalue.MarshalMap(
		NewServerClientUniqueTagItemQuery(entity.ClientID, *entity.ClientDefinedUniqueTag, false))
	if err != nil {
		return false, false, fmt.Errorf("error marshalling key to update sync entity: %w", err)
	}

	updateSyncItem := types.TransactWriteItem{
		Update: &types.Update{
			Key:                                 key,
			ExpressionAttributeNames:            expr.Names(),
			ExpressionAttributeValues:           expr.Values(),
			ConditionExpression:                 expr.Condition(),
			UpdateExpression:                    expr.Update(),
			ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
			TableName:                           aws.String(Table),
		},
	}
	deleteTagItem := types.TransactWriteItem{
		Delete: &types.Delete{
			Key:       tagItemKey,
			TableName: aws.String(Table),
		},
	}

	_, err = dynamo.TransactWriteItems(ctx,
		&dynamodb.TransactWriteItemsInput{
			TransactItems: []types.TransactWriteItem{updateSyncItem, deleteTagItem},
		})
	if err != nil && isTransactConditionalCheckFailed(err) {
		return true, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("error deleting sync item and tag item in a transaction: %w", err)
	}

	// Successfully soft-delete the sync item and delete the tag item.
	return false, true, nil
}

// GetUpdatesForType returns sync entities of a data type where it's mtime is
// later than the client token.
// To do this in dynamoDB, we use (ClientID, DataType#Mtime) as GSI to get a
// list of (ClientID, ID) primary keys with the given condition, then read the
// actual sync item using the list of primary keys.
func (dynamo *Dynamo) GetUpdatesForType(
	ctx context.Context,
	dataType int,
	clientToken int64,
	fetchFolders bool,
	clientID string,
	maxSize int,
) (bool, []SyncEntity, error) {
	syncEntities := []SyncEntity{}

	// Get (ClientID, ID) pairs which are updates after mtime for a data type,
	// sorted by dataType#mTime. e.g. sorted by mtime since dataType is the same.
	dataTypeMtimeLowerBound := strconv.Itoa(dataType) + "#" + strconv.FormatInt(clientToken+1, 10)
	dataTypeMtimeUpperBound := strconv.Itoa(dataType+1) + "#0"
	pkCond := expression.Key(clientIDDataTypeMtimeIdxPk).Equal(expression.Value(clientID))
	skCond := expression.KeyBetween(
		expression.Key(clientIDDataTypeMtimeIdxSk),
		expression.Value(dataTypeMtimeLowerBound),
		expression.Value(dataTypeMtimeUpperBound))
	keyCond := expression.KeyAnd(pkCond, skCond)
	exprs := expression.NewBuilder().WithKeyCondition(keyCond)

	if !fetchFolders { // Filter folder entities out if fetchFolder is false.
		exprs = exprs.WithFilter(
			expression.Equal(expression.Name("Folder"), expression.Value(false)))
	}

	expr, err := exprs.Build()
	if err != nil {
		return false, syncEntities, fmt.Errorf("error building expression to get updates: %w", err)
	}

	input := &dynamodb.QueryInput{
		IndexName:                 aws.String(clientIDDataTypeMtimeIdx),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		KeyConditionExpression:    expr.KeyCondition(),
		FilterExpression:          expr.Filter(),
		ProjectionExpression:      aws.String(projPk),
		TableName:                 aws.String(Table),
		Limit:                     aws.Int32(int32(maxSize)), //nolint:gosec // G115: bounded by maxGUBatchSize=500
	}

	out, err := dynamo.Query(ctx, input)
	if err != nil {
		return false, syncEntities, fmt.Errorf("error doing query to get updates: %w", err)
	}

	hasChangesRemaining := len(out.LastEvaluatedKey) > 0

	count := out.Count
	if count == 0 { // No updates
		return hasChangesRemaining, syncEntities, nil
	}

	// Use return (ClientID, ID) primary keys to get the actual items.
	var outAv []map[string]types.AttributeValue
	var i, j int32
	for i = 0; i < count; i += maxBatchGetItemSize {
		j = min(i+maxBatchGetItemSize, count)

		batchInput := &dynamodb.BatchGetItemInput{
			RequestItems: map[string]types.KeysAndAttributes{
				Table: {
					Keys: out.Items[i:j],
				},
			},
		}

		// Use paginator to automatically handle UnprocessedKeys
		paginator := dynamodb.NewBatchGetItemPaginator(dynamo.Client, batchInput)
		for paginator.HasMorePages() {
			batchOut, batchErr := paginator.NextPage(ctx)
			if batchErr != nil {
				return false, syncEntities, fmt.Errorf("error getting update items in a batch: %w", batchErr)
			}
			outAv = append(outAv, batchOut.Responses[Table]...)
		}
	}

	err = attributevalue.UnmarshalListOfMaps(outAv, &syncEntities)
	if err != nil {
		return false, syncEntities, fmt.Errorf("error unmarshalling updated sync entities: %w", err)
	}

	// filter out any expired items, i.e. history sync entities over 90 days old
	nowUnix := time.Now().Unix()
	var filteredSyncEntities []SyncEntity
	for _, syncEntity := range syncEntities {
		if syncEntity.ExpirationTime != nil && *syncEntity.ExpirationTime > 0 {
			if *syncEntity.ExpirationTime < nowUnix {
				continue
			}
		}
		filteredSyncEntities = append(filteredSyncEntities, syncEntity)
	}

	sort.Sort(SyncEntityByMtime(filteredSyncEntities))
	return hasChangesRemaining, filteredSyncEntities, nil
}

func validatePBEntity(entity *sync_pb.SyncEntity) error {
	if entity == nil {
		return errors.New("validate SyncEntity error: empty SyncEntity")
	}

	if entity.IdString == nil {
		return errors.New("validate SyncEntity error: empty IdString")
	}

	if entity.Version == nil {
		return errors.New("validate SyncEntity error: empty Version")
	}

	if entity.Specifics == nil {
		return errors.New("validate SyncEntity error: nil Specifics")
	}

	return nil
}

// CreateDBSyncEntity converts a protobuf sync entity into a DB sync item.
func CreateDBSyncEntity(entity *sync_pb.SyncEntity, cacheGUID *string, clientID string) (*SyncEntity, error) {
	err := validatePBEntity(entity)
	if err != nil {
		log.Error().Err(err).Msg("Invalid sync_pb.SyncEntity received")
		return nil, fmt.Errorf("error validating protobuf sync entity to create DB sync entity: %w", err)
	}

	// Specifics are always passed and checked by validatePBEntity above.
	var specifics []byte
	specifics, err = proto.Marshal(entity.Specifics)
	if err != nil {
		log.Error().Err(err).Msg("Marshal specifics failed")
		return nil, fmt.Errorf("error marshalling specifics to create DB sync entity: %w", err)
	}

	// Use reflect to find out data type ID defined in protobuf tag.
	structField := reflect.ValueOf(entity.Specifics.SpecificsVariant).Elem().Type().Field(0)
	tag := structField.Tag.Get("protobuf")
	s := strings.Split(tag, ",")
	dataType, _ := strconv.Atoi(s[1])

	if err = checkEntityEncrypted(entity, dataType); err != nil {
		return nil, err
	}

	var uniquePosition []byte
	if entity.UniquePosition != nil {
		uniquePosition, err = proto.Marshal(entity.UniquePosition)
		if err != nil {
			log.Error().Err(err).Msg("Marshal UniquePosition failed")
			return nil, fmt.Errorf("error marshalling unique position to create DB sync entity: %w", err)
		}
	}

	id := *entity.IdString
	var originatorCacheGUID, originatorClientItemID *string
	if cacheGUID != nil {
		if *entity.Version == 0 {
			id = uuid.New().String()
		}
		originatorCacheGUID = cacheGUID
		originatorClientItemID = entity.IdString
	}

	// The client tag hash must be used as the primary key
	// for the history type.
	if dataType == HistoryTypeID {
		id = *entity.ClientTagHash
	}

	now := time.Now()

	var expirationTime *int64
	if dataType == HistoryTypeID || dataType == HistoryDeleteDirectiveTypeID {
		expirationTime = aws.Int64(now.Unix() + HistoryExpirationIntervalSecs)
	}

	nowMillis := aws.Int64(now.UnixMilli())
	// ctime is only used when inserting a new entity, here we use client passed
	// ctime if it is passed, otherwise, use current server time as the creation
	// time. When updating, ctime will be ignored later in the query statement.
	cTime := nowMillis
	if entity.Ctime != nil {
		cTime = entity.Ctime
	}

	dataTypeMtime := strconv.Itoa(dataType) + "#" + strconv.FormatInt(*nowMillis, 10)

	// Set default values on Deleted and Folder attributes for new entities, the
	// default values are specified by sync.proto protocol.
	deleted := entity.Deleted
	folder := entity.Folder
	if *entity.Version == 0 {
		if entity.Deleted == nil {
			deleted = aws.Bool(false)
		}
		if entity.Folder == nil {
			folder = aws.Bool(false)
		}
	}

	return &SyncEntity{
		ClientID:               clientID,
		ID:                     id,
		ParentID:               entity.ParentIdString,
		Version:                entity.Version,
		Ctime:                  cTime,
		Mtime:                  nowMillis,
		Name:                   entity.Name,
		NonUniqueName:          entity.NonUniqueName,
		ServerDefinedUniqueTag: entity.ServerDefinedUniqueTag,
		Deleted:                deleted,
		OriginatorCacheGUID:    originatorCacheGUID,
		OriginatorClientItemID: originatorClientItemID,
		ClientDefinedUniqueTag: entity.ClientTagHash,
		Specifics:              specifics,
		Folder:                 folder,
		UniquePosition:         uniquePosition,
		DataType:               aws.Int(dataType),
		DataTypeMtime:          aws.String(dataTypeMtime),
		ExpirationTime:         expirationTime,
	}, nil
}

// CreatePBSyncEntity converts a DB sync item to a protobuf sync entity.
func CreatePBSyncEntity(entity *SyncEntity) (*sync_pb.SyncEntity, error) {
	pbEntity := &sync_pb.SyncEntity{
		IdString:               &entity.ID,
		ParentIdString:         entity.ParentID,
		Version:                entity.Version,
		Mtime:                  entity.Mtime,
		Ctime:                  entity.Ctime,
		Name:                   entity.Name,
		NonUniqueName:          entity.NonUniqueName,
		ServerDefinedUniqueTag: entity.ServerDefinedUniqueTag,
		ClientTagHash:          entity.ClientDefinedUniqueTag,
		OriginatorCacheGuid:    entity.OriginatorCacheGUID,
		OriginatorClientItemId: entity.OriginatorClientItemID,
		Deleted:                entity.Deleted,
		Folder:                 entity.Folder,
	}

	if entity.Specifics != nil {
		pbEntity.Specifics = &sync_pb.EntitySpecifics{}
		err := proto.Unmarshal(entity.Specifics, pbEntity.Specifics)
		if err != nil {
			log.Error().Err(err).Msg("Unmarshal specifics failed")
			return nil, fmt.Errorf("error unmarshalling specifics to create protobuf sync entity: %w", err)
		}
	}

	if entity.UniquePosition != nil {
		pbEntity.UniquePosition = &sync_pb.UniquePosition{}
		err := proto.Unmarshal(entity.UniquePosition, pbEntity.UniquePosition)
		if err != nil {
			log.Error().Err(err).Msg("Unmarshal UniquePosition failed")
			return nil, fmt.Errorf("error unmarshalling unique position to create protobuf sync entity: %w", err)
		}
	}

	return pbEntity, nil
}
