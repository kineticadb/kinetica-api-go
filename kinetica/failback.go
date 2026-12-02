package kinetica

// Fail-back to the primary cluster after an HA failover.
//
// When a failover moves a connection off the primary cluster, a poller
// starts checking the primary every fail-back polling interval (at least a
// second). Once the primary passes three checks (see pollPrimary), the poller
// switches the connection back to it at once, from its own goroutine (see
// failBackToPrimaryCluster), and stops.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// minFailbackPollingInterval is the shortest wait between polls.
const minFailbackPollingInterval = time.Second

// The status keys and values the poller reads.
const (
	haStatusKey                  = "ha_status"
	haStatusDrainedKey           = "drained"
	haStatusDrainedValueDraining = "draining"
)

// primaryAccess is what the poller takes from the connection to check the
// primary with: its transport and headers for the ping, and its credentials
// and trust settings for a connection to the primary.
type primaryAccess struct {
	transport *transport
	headers   *headerState
	username  string
	password  string
	// oauthToken is the connection's OAuth token, sent in place of the
	// username and password when set: a connection authenticated by a token
	// alone has no other credentials to check its primary with.
	oauthToken         string
	bypassSSLCertCheck bool
	// trustStoreFilePath and trustStorePassword are the connection's trust
	// store.
	trustStoreFilePath string
	trustStorePassword string
	logConfigFile      string
	logger             *zap.Logger
}

// failbackPoller is a running fail-back poller.
type failbackPoller struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// startFailbackPoller starts polling primary, every interval, until it is
// ready, then calls failBack and stops, or until ctx ends. The first poll is
// immediate.
func startFailbackPoller(ctx context.Context, primary *url.URL, access primaryAccess, interval time.Duration,
	failBack func(context.Context)) *failbackPoller {
	log := access.logger.Sugar()
	log.Debugf("Starting the fail-back poller for primary cluster %s", primary)
	ctx, cancel := context.WithCancel(ctx)
	poller := &failbackPoller{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(poller.done)
		for {
			log.Debugf("Polling primary cluster %s for fail-back...", primary)
			if pollPrimary(ctx, access, primary) {
				log.Infof("Failback to primary cluster at [%s] succeeded", primary)
				failBack(ctx)
				log.Debug("Poll successful. Stopping the poller...")
				return
			}
			timer := time.NewTimer(interval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
	}()
	return poller
}

// isRunning reports whether the poll is still going on.
func (p *failbackPoller) isRunning() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// stop stops the poll and waits for it to end.
func (p *failbackPoller) stop() {
	p.cancel()
	<-p.done
}

// pollPrimary reports whether the primary can take requests again.
//
//  1. Its head node answers the liveness ping.
//  2. A connection to it alone (no failover, no auto-discovery), made with
//     the credentials of the connection being failed back, its OAuth token
//     included, and its trust settings, reports HA queues that are not still
//     draining.
//  3. It runs SELECT <now> and returns that value.
//
// A primary that reports no ha_status at all fails the second check, so the
// connection does not fail back to it.
func pollPrimary(ctx context.Context, access primaryAccess, primary *url.URL) bool {
	log := access.logger.Sugar()
	// The liveness ping goes through the connection, with its headers
	if !isKineticaRunningAt(ctx, access.transport, access.headers, primary) {
		log.Debugf("Kinetica is not running at URL: [%s]", primary)
		return false
	}

	options := NewKineticaOptions().
		SetDisableAutoDiscovery(true).
		SetDisableFailover(true).
		SetUsername(access.username).
		SetPassword(access.password).
		SetOAuthToken(access.oauthToken).
		SetByPassSslCertCheck(access.bypassSSLCertCheck).
		SetTrustStoreFilePath(access.trustStoreFilePath).
		SetTrustStorePassword(access.trustStorePassword).
		SetLogConfigFile(access.logConfigFile).
		SetLogger(access.logger)
	db, err := Connect(ctx, []string{primary.String()}, options)
	if err != nil {
		log.Debugf("Could not connect to Kinetica: %v", err)
		return false
	}
	defer db.Close()

	var status *string
	if response, err := db.ShowSystemStatusRaw(withOwnRead(ctx)); err == nil {
		if value, ok := response.StatusMap[haStatusKey]; ok {
			status = &value
		}
	}
	var drained *string
	if status != nil {
		var info any
		if json.Unmarshal([]byte(*status), &info) == nil {
			if value, ok := jsonStringOK(info, haStatusDrainedKey); ok {
				drained = &value
			}
		}
	}
	switch {
	case drained == nil:
		log.Warnf("Could not parse system status block [%s] for URL: [%s]", nullable(status), primary)
		return false
	case *drained == haStatusDrainedValueDraining:
		log.Debugf("Kinetica running on primary cluster at [%s], but HA queues are still draining", primary)
		return false
	}

	// The check pages through a table of its own, dropped after (see
	// selectOneValue)
	timeCheck := time.Now().UnixMilli()
	value, count, err := selectOneValue(ctx, db, fmt.Sprintf("SELECT %d", timeCheck))
	if err != nil {
		log.Warnf("Kinetica running on primary cluster at [%s], but query check failed: [%v]", primary, err)
		return false
	}
	if count != 1 {
		log.Debugf("Kinetica running on primary cluster at [%s], but query check failed to return expected result "+
			"count--instead [%d]", primary, count)
		return false
	}
	long, ok := value.(int64)
	if !ok {
		log.Warnf("Kinetica running on primary cluster at [%s], but query check failed: [not a long: %v]", primary, value)
		return false
	}
	if long != timeCheck {
		log.Debugf("Kinetica running on primary cluster at [%s], but query check failed to return expected result"+
			"--instead [%d] != [%d]", primary, long, timeCheck)
		return false
	}
	return true
}

// selectOneValue runs a query, paging through a table of its own that is
// dropped after, and returns the first column of the first record and the
// number of records in all.
func selectOneValue(ctx context.Context, db *Kinetica, statement string) (any, int64, error) {
	pagingTable := strings.ReplaceAll(uuid.NewString(), "-", "_")
	response, err := db.ExecuteSql(withOwnRead(ctx), &ExecuteSqlRequest{
		Statement: statement,
		Offset:    0,
		Limit:     10000,
		Encoding:  "binary",
		Data:      [][]byte{},
		Options:   map[string]string{"paging_table": pagingTable},
	})
	if err != nil {
		return nil, 0, err
	}
	defer clearPagingTables(ctx, db, response)
	if response.TotalNumberOfRecords == 0 {
		return nil, 0, nil
	}

	_, records, err := decodeDynamicResponse(response.ResponseSchemaStr, response.BinaryEncodedResponse)
	if err != nil {
		return nil, response.TotalNumberOfRecords, err
	}
	if len(records) == 0 {
		return nil, response.TotalNumberOfRecords, nil
	}
	first, _ := records[0].Get(0)
	return first.Interface(), response.TotalNumberOfRecords, nil
}

// clearPagingTables drops the tables a query paged through: its paging table
// and the other result tables the response lists. A table that cannot be
// dropped is logged and skipped.
func clearPagingTables(ctx context.Context, db *Kinetica, response *ExecuteSqlResponse) {
	if response.PagingTable == "" {
		return
	}
	tables := []string{response.PagingTable}
	if resultTables := response.Info["result_table_list"]; resultTables != "" {
		for _, table := range splitDroppingTrailingEmpty(resultTables, ",") {
			if table != response.PagingTable {
				tables = append(tables, table)
			}
		}
	}
	for _, table := range tables {
		_, err := db.ClearTable(ctx, &ClearTableRequest{
			TableName: table,
			Options:   map[string]string{"no_error_if_not_exists": "true"},
		})
		if err != nil {
			db.log().Sugar().Debugf("Error in deleting paging table <%s>: %v", table, err)
		}
	}
}
