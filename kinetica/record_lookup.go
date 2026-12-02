package kinetica

// The paged lookup of a record retriever: the records one lookup matches,
// read from the server a page at a time.
//
//	lookup, err := retriever.Lookup(nil, "status = 'active'", 10000)
//	for record, err := range lookup.All(ctx) {
//		if err != nil {
//			return err
//		}
//		...
//	}

import (
	"context"
	"iter"
)

// Lookup is the records one lookup returns, read a page at a time in a
// single pass. A retriever's Lookup method makes one.
//
// On a replicated table every page is taken from one worker rank, drawn at
// random when the first page is read: each rank holds the whole table in an
// order of its own, so a page from another rank could repeat or skip
// records. A lookup read with GetByKeyWithOffset has no such identity, one
// call cannot know whether the next is its next page, so the retriever sends
// every call with one filter to one rank; lookups made here are spread over
// the ranks lookup by lookup. Should the routing be rebuilt during the pass,
// the rank leaving the cluster, a failover, a change of shard mapping, the
// pass fails rather than go on from another rank; and a sort set on the
// retriever during the pass is asked of that rank, which refuses it, rather
// than moving the remaining pages to the head node in another order.
//
// A Lookup is not safe for concurrent use.
type Lookup[T any] struct {
	retriever  *TypedRecordRetriever[T]
	keyValues  []ShardKeyValue
	expression string
	// pageSize is the limit sent with each page: EndOfSet for the server's
	// own page size.
	pageSize int64
	// pin binds the pass to the worker rank drawn for a replicated table's
	// pages once the first of them is read; see retrievalPin.
	pin *retrievalPin

	// page is the page last read, and position the next of its records to
	// hand out.
	page     []T
	position int
	// offset is where the next page starts.
	offset int64
	// started is whether a page has been read, more whether another is to
	// be, and total the count of matching records the last page reported.
	started bool
	more    bool
	total   int64
	// iterated is whether the single pass has begun.
	iterated bool
}

// Lookup makes a lookup whose records are read a page at a time; see the
// Lookup type. Nothing is sent here, and no rank is drawn: the pages are
// read as the lookup is iterated, or its first one when its size is asked
// for, and the first page draws the rank where one is needed, so that a
// change of routing before it does not fail the lookup. A replicated table
// with no live worker rank fails the first page, not the making.
//
// keyValues and expression are as for GetByKey, and either may be empty.
// pageSize is how many records to read from the server at a time; zero or
// less is the server's own page size.
func (r *TypedRecordRetriever[T]) Lookup(keyValues []ShardKeyValue, expression string, pageSize int) (*Lookup[T], error) {
	lookup := &Lookup[T]{retriever: r, keyValues: keyValues, expression: expression, pageSize: EndOfSet, more: true,
		pin: &retrievalPin{}}
	if pageSize > 0 {
		lookup.pageSize = int64(pageSize)
	}
	return lookup, nil
}

// Size returns how many records the lookup matches in all, as the page last
// read reported it. It reads the first page if none has been read; the pass
// over the lookup then begins with that page.
func (l *Lookup[T]) Size(ctx context.Context) (_ int64, err error) {
	ctx, span := l.retriever.kinetica.tracer.Start(ctx, "kinetica.Lookup.Size()")
	defer endSpan(span, &err)
	if !l.started {
		if err = l.readPage(ctx); err != nil {
			return 0, err
		}
	}
	return l.total, nil
}

// All returns the lookup's records, for a range loop, reading a page from
// the server whenever the one before it has been handed out. A failure to
// read a page is yielded with the zero value of T, and ends the loop; so
// does the end of ctx, checked before each page is read.
//
// A lookup is read once: ranging over it a second time, whether the first
// pass ended, failed or was broken off, yields an error. Make another lookup
// for a second pass.
func (l *Lookup[T]) All(ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		// The span is the pass: it ends with the loop, and records the
		// failure that ends it
		ctx, span := l.retriever.kinetica.tracer.Start(ctx, "kinetica.Lookup.All()")
		var err error
		defer endSpan(span, &err)

		var zero T
		if l.iterated {
			err = NewError(KindConfig, "A lookup is read once; make another for a second pass")
			yield(zero, err)
			return
		}
		l.iterated = true

		for {
			for l.position < len(l.page) {
				record := l.page[l.position]
				l.page[l.position] = zero
				l.position++
				if !yield(record, nil) {
					return
				}
			}
			if l.started && !l.more {
				return
			}
			if err = l.readPage(ctx); err != nil {
				yield(zero, err)
				return
			}
		}
	}
}

// readPage reads the next page, and works out whether another follows it.
func (l *Lookup[T]) readPage(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return NewCausedError("The lookup was ended before its next page was read: "+err.Error(), err)
	}
	response, err := l.retriever.getByKey(ctx, l.keyValues, l.expression, l.offset, l.pageSize, l.pin)
	if err != nil {
		return err
	}
	l.started = true
	l.page = response.Data
	l.position = 0
	l.offset += int64(len(l.page))
	l.total = response.TotalNumberOfRecords
	// Read on while the count says records remain, whatever the reply's own
	// flag says: a worker rank's reply can report no more records while its
	// count says otherwise
	l.more = len(l.page) > 0 && (response.HasMoreRecords || l.offset < l.total)

	from := "the head node"
	if l.pin.worker != nil {
		from = trimmedURL(l.pin.worker)
	}
	l.retriever.kinetica.log().Sugar().Debugf("Lookup page of %d record(s) at offset %d; has_more_records=%v, total=%d, from %s",
		len(l.page), l.offset-int64(len(l.page)), response.HasMoreRecords, l.total, from)
	return nil
}
