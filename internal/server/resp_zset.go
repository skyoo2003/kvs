package server

import (
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/skyoo2003/kvs/internal/resp"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

const respOptWithScores = "WITHSCORES"

// respZAddOptions holds the flags ZADD accepts.
type respZAddOptions struct {
	nx      bool
	xx      bool
	changed bool
	greater bool
	less    bool
}

// parseZAddOptions consumes the leading flags and reports where the score and member pairs
// begin.
func parseZAddOptions(args [][]byte) (respZAddOptions, int, error) {
	var opts respZAddOptions

	at := 2
	for ; at < len(args); at++ {
		switch respUpper(args[at]) {
		case respOptNX:
			opts.nx = true
		case respOptXX:
			opts.xx = true
		case "CH":
			opts.changed = true
		case respOptGT:
			opts.greater = true
		case respOptLT:
			opts.less = true
		case respCmdIncr:
			return opts, 0, errRESPNoIncrOption
		default:
			// Anything else starts the score and member pairs.
			return opts, at, opts.validate()
		}
	}

	return opts, at, opts.validate()
}

func (o respZAddOptions) validate() error {
	if o.nx && (o.xx || o.greater || o.less) {
		return errRESPSyntax
	}
	if o.greater && o.less {
		return errRESPSyntax
	}

	return nil
}

// keeps reports whether the GT or LT flag makes the server hold on to the current score.
func (o respZAddOptions) keeps(current, next float64) bool {
	return (o.greater && next <= current) || (o.less && next >= current)
}

// apply writes the parsed pairs into zset, reporting how many members were new and how many
// existing scores it replaced.
func (o respZAddOptions) apply(
	zset *respZSet, pairs [][]byte, scores []float64,
) (added, changed int64, delta respDelta) {
	for i, score := range scores {
		member := string(pairs[i*2+1])
		current, present := zset.score(member)

		switch {
		case (o.nx && present) || (o.xx && !present):
			continue
		case present && (o.keeps(current, score) || current == score):
			continue
		case present:
			changed++
		default:
			added++
		}

		zset.set(member, score)
		delta.Add = append(delta.Add, member)
		delta.Scores = append(delta.Scores, respScore(score))
	}

	return added, changed, delta
}

func (c *respConn) cmdZAdd(args [][]byte) error {
	opts, at, err := parseZAddOptions(args)
	if err != nil {
		return c.writeFailure(err)
	}

	pairs := args[at:]
	if len(pairs) == 0 || len(pairs)%2 != 0 {
		return c.wrongArgs(string(args[0]))
	}

	// Parse every score before touching the store, so a bad argument cannot leave a
	// half-applied command behind.
	scores := make([]float64, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		score, scoreErr := respParseScore(pairs[i])
		if scoreErr != nil {
			return c.writeFailure(scoreErr)
		}
		scores = append(scores, score)
	}

	var added, changed int64
	if err := c.write(func(tx *kvs.Tx) error {
		entry, exists := tx.Get(string(args[1]))
		zset := newRESPZSet()
		if exists {
			stored, typeErr := respZSetOf(entry)
			if typeErr != nil {
				return typeErr
			}
			zset = stored
		}

		var delta respDelta
		added, changed, delta = opts.apply(zset, pairs, scores)
		if added+changed > 0 {
			respStoreCollection(tx, string(args[1]), entry, zset, zset.len(), &delta)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	if opts.changed {
		return c.writer.WriteInt(added + changed)
	}

	return c.writer.WriteInt(added)
}

func (c *respConn) cmdZRem(args [][]byte) error {
	var removed int64

	if err := c.write(func(tx *kvs.Tx) error {
		entry, ok := tx.Get(string(args[1]))
		if !ok {
			return nil
		}

		zset, err := respZSetOf(entry)
		if err != nil {
			return err
		}

		var delta respDelta
		for _, member := range args[2:] {
			if zset.remove(string(member)) {
				delta.Remove = append(delta.Remove, string(member))
				removed++
			}
		}
		if removed > 0 {
			respStoreCollection(tx, string(args[1]), entry, zset, zset.len(), &delta)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writer.WriteInt(removed)
}

// cmdZScore handles ZSCORE and ZMSCORE, which differ only in how many members they take.
func (c *respConn) cmdZScore(args [][]byte) error {
	scores := make([]*float64, 0, len(args)-2)

	if err := c.read(func(tx *kvs.ReadTx) error {
		zset, err := respReadZSet(tx, string(args[1]))
		if err != nil {
			return err
		}

		for _, member := range args[2:] {
			score, present := zset.score(string(member))
			if !present {
				scores = append(scores, nil)

				continue
			}
			scores = append(scores, &score)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	if respUpper(args[0]) != respCmdZScore {
		if err := c.writer.WriteArrayHeader(len(scores)); err != nil {
			return err
		}
	}
	for _, score := range scores {
		var err error
		if score == nil {
			err = c.writer.WriteNull()
		} else {
			err = c.writer.WriteDouble(*score)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *respConn) cmdZCard(args [][]byte) error {
	var size int

	if err := c.read(func(tx *kvs.ReadTx) error {
		zset, err := respReadZSet(tx, string(args[1]))
		if err != nil {
			return err
		}
		size = zset.len()

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writer.WriteInt(int64(size))
}

func (c *respConn) cmdZCount(args [][]byte) error {
	low, high, err := respParseScoreRange(args[2], args[3])
	if err != nil {
		return c.writeFailure(err)
	}

	var count int64
	if err := c.read(func(tx *kvs.ReadTx) error {
		zset, err := respReadZSet(tx, string(args[1]))
		if err != nil {
			return err
		}

		for _, score := range zset.members() {
			if low.atLeast(score) && high.atMost(score) {
				count++
			}
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writer.WriteInt(count)
}

func (c *respConn) cmdZIncrBy(args [][]byte) error {
	delta, err := respParseScore(args[2])
	if err != nil {
		return c.writeFailure(err)
	}

	var result float64
	if err := c.write(func(tx *kvs.Tx) error {
		entry, exists := tx.Get(string(args[1]))
		zset := newRESPZSet()
		if exists {
			stored, typeErr := respZSetOf(entry)
			if typeErr != nil {
				return typeErr
			}
			zset = stored
		}

		current, _ := zset.score(string(args[3]))
		result = current + delta
		if math.IsNaN(result) {
			return errRESPNaNResult
		}
		zset.set(string(args[3]), result)
		delta := respDelta{Add: []string{string(args[3])}, Scores: []respScore{respScore(result)}}
		respStoreCollection(tx, string(args[1]), entry, zset, zset.len(), &delta)

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writer.WriteDouble(result)
}

// respZRangeOptions says how a command of the ZRANGE family selects and what it answers with.
type respZRangeOptions struct {
	byScore    bool
	reverse    bool
	withScores bool
	offset     int
	limit      int
}

// respZRangeNamed holds the commands whose names already say what the BYSCORE and REV of ZRANGE do.
var respZRangeNamed = map[string]respZRangeOptions{
	respCmdZRangeByScore:    {byScore: true},
	respCmdZRevRange:        {reverse: true},
	respCmdZRevRangeByScore: {byScore: true, reverse: true},
}

// parseZRangeOptions reads the trailing options. Only ZRANGE takes BYSCORE and REV, and each once.
func parseZRangeOptions(args [][]byte) (respZRangeOptions, error) {
	opts, named := respZRangeNamed[respUpper(args[0])]
	opts.limit = -1

	for i := 4; i < len(args); i++ {
		switch option := respUpper(args[i]); {
		case option == respOptWithScores:
			opts.withScores = true
		case option == "LIMIT" && i+2 < len(args):
			var err error
			if opts.offset, opts.limit, err = respParseIndexPair(args[i+1], args[i+2]); err != nil {
				return opts, err
			}
			i += 2
		case option == "REV" && !named && !opts.reverse:
			opts.reverse = true
		case option == "BYSCORE" && !named && !opts.byScore:
			opts.byScore = true
		default:
			return opts, errRESPSyntax
		}
	}

	// Redis cannot tell a limit of -1 from none, so it lets that one through.
	if opts.limit != -1 && !opts.byScore {
		return opts, errRESPLimitByRank
	}

	return opts, nil
}

// page applies LIMIT to the members a score range selected. A negative count means all of them, and a
// negative offset none.
func (o respZRangeOptions) page(members []string) []string {
	if o.offset < 0 || o.offset >= len(members) {
		return nil
	}
	members = members[o.offset:]
	if o.limit >= 0 && o.limit < len(members) {
		members = members[:o.limit]
	}

	return members
}

// cmdZRange handles ZRANGE, ZREVRANGE, ZRANGEBYSCORE, and ZREVRANGEBYSCORE, which select by position in
// the sorted order or by score. A reversed score range takes its bounds highest first, as Redis does.
func (c *respConn) cmdZRange(args [][]byte) error {
	opts, err := parseZRangeOptions(args)
	if err != nil {
		return c.writeFailure(err)
	}

	var start, end int
	var low, high respScoreBound
	switch {
	case opts.byScore && opts.reverse:
		low, high, err = respParseScoreRange(args[3], args[2])
	case opts.byScore:
		low, high, err = respParseScoreRange(args[2], args[3])
	default:
		start, end, err = respParseIndexPair(args[2], args[3])
	}
	if err != nil {
		return c.writeFailure(err)
	}

	var members []string
	var scores []float64
	if err := c.read(func(tx *kvs.ReadTx) error {
		zset, err := respReadZSet(tx, string(args[1]))
		if err != nil {
			return err
		}

		members = zset.sorted()
		if opts.byScore {
			members = zset.between(low, high)
		}
		if opts.reverse {
			// It copies, because the cached order must not be reversed in place.
			members = slices.Clone(members)
			slices.Reverse(members)
		}
		if opts.byScore {
			members = opts.page(members)
		} else {
			from, to, _ := respRange(start, end, len(members))
			members = members[from:to]
		}
		if opts.withScores {
			scores = respScoresOf(members, zset)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	if !opts.withScores {
		return c.writer.WriteStrings(members)
	}

	return c.writeScored(members, scores, true)
}

// cmdZRemRangeByScore goes over the scores rather than the sorted order, which the write that usually
// comes before it has dropped.
func (c *respConn) cmdZRemRangeByScore(args [][]byte) error {
	low, high, err := respParseScoreRange(args[2], args[3])
	if err != nil {
		return c.writeFailure(err)
	}

	var delta respDelta
	if err := c.write(func(tx *kvs.Tx) error {
		entry, ok := tx.Get(string(args[1]))
		if !ok {
			return nil
		}

		zset, err := respZSetOf(entry)
		if err != nil {
			return err
		}

		for member, score := range zset.members() {
			if low.atLeast(score) && high.atMost(score) {
				zset.remove(member)
				delta.Remove = append(delta.Remove, member)
			}
		}
		if len(delta.Remove) > 0 {
			respStoreCollection(tx, string(args[1]), entry, zset, zset.len(), &delta)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writer.WriteInt(int64(len(delta.Remove)))
}

func (c *respConn) cmdZPopMin(args [][]byte) error {
	if len(args) > 3 {
		return c.writeFailure(errRESPSyntax)
	}
	count, hasCount, err := respParseOptionalCount(args)
	if err != nil {
		return c.writeFailure(err)
	}

	var lowest []string
	var scores []float64
	if err := c.write(func(tx *kvs.Tx) error {
		entry, ok := tx.Get(string(args[1]))
		if !ok {
			return nil
		}

		zset, err := respZSetOf(entry)
		if err != nil {
			return err
		}

		lowest = zset.sorted()[:min(count, zset.len())]
		if len(lowest) == 0 {
			return nil
		}
		scores = respScoresOf(lowest, zset)
		zset.removeLowest(len(lowest))
		respStoreCollection(tx, string(args[1]), entry, zset, zset.len(), &respDelta{Remove: lowest})

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	return c.writeScored(lowest, scores, hasCount)
}

// cmdZRank handles ZRANK and ZREVRANK.
func (c *respConn) cmdZRank(args [][]byte) error {
	reverse := respUpper(args[0]) == respCmdZRevRank
	rank := int64(-1)

	if err := c.read(func(tx *kvs.ReadTx) error {
		zset, err := respReadZSet(tx, string(args[1]))
		if err != nil {
			return err
		}

		members := zset.sorted()
		if reverse {
			members = zset.reversed()
		}
		if at := slices.Index(members, string(args[2])); at >= 0 {
			rank = int64(at)
		}

		return nil
	}); err != nil {
		return c.writeFailure(err)
	}

	if rank < 0 {
		return c.writer.WriteNull()
	}

	return c.writer.WriteInt(rank)
}

// cmdZScan walks a sorted set by member name rather than by score, because a cursor has to
// resume in an order that does not move when a score changes. The SCAN family promises no
// ordering, so this costs nothing a client is entitled to.
func (c *respConn) cmdZScan(args [][]byte) error {
	return c.runCollectionScan(args, func(tx *kvs.ReadTx, key string) ([]string, func(string) []string, error) {
		zset, err := respReadZSet(tx, key)
		if err != nil {
			return nil, nil, err
		}

		return slices.Sorted(maps.Keys(zset.members())), func(member string) []string {
			score, _ := zset.score(member)

			return []string{member, resp.FormatFloat(score)}
		}, nil
	})
}

// respScoreBound is one end of a score range. Redis writes an exclusive bound with a
// leading parenthesis and accepts -inf and +inf.
type respScoreBound struct {
	value     float64
	exclusive bool
}

func (b respScoreBound) atLeast(score float64) bool {
	if b.exclusive {
		return score > b.value
	}

	return score >= b.value
}

func (b respScoreBound) atMost(score float64) bool {
	if b.exclusive {
		return score < b.value
	}

	return score <= b.value
}

func respParseScoreRange(low, high []byte) (lowBound, highBound respScoreBound, err error) {
	if lowBound, err = respParseScoreBound(low); err != nil {
		return lowBound, respScoreBound{}, err
	}

	highBound, err = respParseScoreBound(high)

	return lowBound, highBound, err
}

func respParseScoreBound(raw []byte) (respScoreBound, error) {
	text := string(raw)
	bound := respScoreBound{}
	if after, found := strings.CutPrefix(text, "("); found {
		bound.exclusive, text = true, after
	}

	value, err := respParseFloat(text)
	if err != nil {
		return bound, errRESPMinMaxFloat
	}
	bound.value = value

	return bound, nil
}

// respParseScore reads a ZADD score. Redis accepts the infinities but refuses NaN.
func respParseScore(raw []byte) (float64, error) {
	return respParseFloat(string(raw))
}

func respScoresOf(members []string, zset *respZSet) []float64 {
	scores := make([]float64, 0, len(members))
	for _, member := range members {
		score, _ := zset.score(member)
		scores = append(scores, score)
	}

	return scores
}

// writeScored answers with each member and its score in turn. RESP3 makes every pair an array of its own,
// except where Redis can only answer with one pair, as ZPOPMIN without a count does.
func (c *respConn) writeScored(members []string, scores []float64, nest bool) error {
	nest = nest && c.writer.Protocol() == resp.RESP3
	size := 2 * len(members)
	if nest {
		size = len(members)
	}
	if err := c.writer.WriteArrayHeader(size); err != nil {
		return err
	}

	for i, member := range members {
		if nest {
			if err := c.writer.WriteArrayHeader(2); err != nil {
				return err
			}
		}
		if err := c.writer.WriteBulkString(member); err != nil {
			return err
		}
		if err := c.writer.WriteDouble(scores[i]); err != nil {
			return err
		}
	}

	return nil
}
