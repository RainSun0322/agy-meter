package server

import (
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

// Administrators can bring in the files that the offline program writes. A call counts once, whether it
// was reported or came in one file or in several. What each file brought stays on record, so that it can
// be taken back: import_calls has all calls of a file, and "counted" tells which of them are in the usage
// because of it. Once a device has reported a call itself, that has nothing to do with files any more.

const maxImport = 64 << 20 // after decompression

// arrival is what an administrator gets to see of a file before it counts.
type arrival struct {
	Device   string         `json:"device"`
	OS       string         `json:"os"`
	Arch     string         `json:"arch"`
	Version  string         `json:"version"`
	MadeAt   int64          `json:"made_at"`
	From     int64          `json:"from"`
	To       int64          `json:"to"`
	Problem  string         `json:"problem,omitempty"`
	Calls    int            `json:"calls"` // in the file
	Fresh    sum            `json:"fresh"` // of these, the ones that were not counted before
	Users    []choice       `json:"users"`
	Owner    int64          `json:"owner"`            // whose usage it is, or 0 if there is no telling
	Others   []string       `json:"others,omitempty"` // who else has the same file already
	Known    []choice       `json:"known"`            // accounts of the owner
	Accounts []*destination `json:"accounts"`
}

// destination says where the calls of an account in the file go to.
type destination struct {
	Key    string `json:"key"`             // as the file calls it, or empty for the calls of nobody in particular
	Email  string `json:"email,omitempty"` // masked
	To     int64  `json:"to"`              // an account of the owner, or 0 for a new one or none
	Calls  int64  `json:"calls"`
	Tokens int64  `json:"tokens"`
}

func readImport(w http.ResponseWriter, r *http.Request, now int64) (*offline.File, error) {
	body := io.Reader(http.MaxBytesReader(w, r.Body, maxImport))
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(body)
		if err != nil {
			return nil, bad("无法解压请求")
		}
		body = io.LimitReader(z, maxImport)
	}
	f, err := offline.Read(body)
	if err != nil {
		return nil, bad("%s", err)
	}
	if f.MadeAt > now+86400 || f.To > f.MadeAt+86400 || f.From >= f.To {
		return nil, bad("文件里的时间不对，请检查那台设备的时钟")
	}
	if len(f.Accounts) > 100 || len(f.Quota) > api.MaxBatch {
		return nil, bad("文件里的账号太多")
	}
	keys := map[string]bool{"": true, api.AcctAPIKey: true}
	for _, a := range f.Accounts {
		if a.Key == "" || !strings.Contains(a.Email, "***") {
			return nil, bad("文件里的账号信息不对") // an unmasked address must never be stored
		}
		keys[a.Key] = true
	}
	for i := range f.Usage {
		if c := &f.Usage[i]; c.ID == "" || len(c.ID) > 200 || c.TS < f.From || c.TS >= f.To || !plausible(c, now) || !keys[c.Acct] {
			return nil, bad("文件里第 %d 次调用的数据不对", i+1)
		}
	}
	return f, nil
}

// saveImport adds a file to the usage of a user. With "dry" it only tells what would happen.
func (s *Server) saveImport(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	ctx, now, q := r.Context(), s.now().Unix(), r.URL.Query()
	f, err := readImport(w, r, now)
	if err != nil {
		return err
	}
	out := &arrival{Device: clip(f.Device, 40), OS: clip(f.Client.OS, 20), Arch: clip(f.Client.Arch, 20), Version: clip(f.Client.Version, 40),
		MadeAt: f.MadeAt, From: f.From, To: f.To, Problem: clip(f.Problem, 4000), Calls: len(f.Usage), Users: []choice{}, Known: []choice{}, Accounts: []*destination{}}
	if out.Device == "" {
		out.Device = "未命名设备"
	}
	if out.Users, err = s.everybody(ctx); err != nil {
		return err
	}
	if out.Owner, _ = strconv.ParseInt(q.Get("owner"), 10, 64); out.Owner == 0 {
		if out.Owner, err = s.guessOwner(ctx, out, f); err != nil {
			return err
		}
	}
	if err := s.destinations(ctx, v, out, f); err != nil {
		return err
	}
	for _, x := range q["to"] {
		key, id, _ := strings.Cut(x, ":")
		for _, d := range out.Accounts {
			if d.Key == key {
				d.To, _ = strconv.ParseInt(id, 10, 64)
			}
		}
	}
	dry := q.Get("dry") == "1"
	if out.Owner == 0 {
		if !dry {
			return bad("请选择用户")
		}
		return reply(w, out)
	}
	if out.Others, err = s.others(ctx, out.Owner, f.Sum); err != nil {
		return err
	}
	factor, err := s.factors(ctx)
	if err != nil {
		return err
	}
	var models []string
	undo := errors.New("only a look")
	err = s.tx(ctx, func(tx *sql.Tx) error {
		id, fresh, err := s.bring(tx, out, f, now)
		if err != nil {
			return err
		}
		models = fresh
		if err := s.worth(tx, id, factor, &out.Fresh); err != nil {
			return err
		}
		switch {
		case dry:
			return undo
		case out.Fresh.Calls == 0:
			return bad("没有新的用量，这个文件里的都已经统计过")
		}
		return nil
	})
	if errors.Is(err, undo) {
		return reply(w, out)
	}
	if err != nil {
		return err
	}
	if len(models) > 0 {
		if err := errors.Join(s.groupModels(ctx), s.adoptPrices(ctx, models)); err != nil {
			s.log.Print(err)
		}
	}
	s.log.Printf("管理员 %s 导入了设备「%s」的 %d 次调用", v.Name, out.Device, out.Fresh.Calls)
	return reply(w, out)
}

// others finds the users for whom the same file counts. Calls are only recognised if they are of one user.
func (s *Server) others(ctx context.Context, owner int64, sum string) (out []string, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT u.username FROM imports i JOIN users u ON u.id=i.user_id WHERE i.sum=? AND i.user_id<>? AND i.undone_at=0 ORDER BY 1`, sum, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (s *Server) everybody(ctx context.Context) ([]choice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,username FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []choice{}
	for rows.Next() {
		var c choice
		if err := rows.Scan(&c.ID, &c.Name); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// guessOwner finds the only user with such an account, or else the only one with such a device.
func (s *Server) guessOwner(ctx context.Context, x *arrival, f *offline.File) (int64, error) {
	if len(x.Users) == 1 {
		return x.Users[0].ID, nil
	}
	args := []any{x.Device}
	for _, a := range f.Accounts {
		args = append(args, a.Email)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,EXISTS(SELECT 1 FROM devices WHERE user_id=users.id AND name=?1) OR EXISTS(SELECT 1 FROM imports WHERE user_id=users.id AND name=?1 AND undone_at=0),
		EXISTS(SELECT 1 FROM accounts WHERE user_id=users.id AND email IN (`+marks(len(f.Accounts))+`)) FROM users`, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var both, account, device []int64
	for rows.Next() {
		var id int64
		var here, theirs bool
		if err := rows.Scan(&id, &here, &theirs); err != nil {
			return 0, err
		}
		if here && theirs {
			both = append(both, id)
		}
		if theirs {
			account = append(account, id)
		}
		if here {
			device = append(device, id)
		}
	}
	for _, ids := range [][]int64{both, account, device} {
		if len(ids) == 1 {
			return ids[0], rows.Err()
		}
		if len(ids) > 1 {
			break
		}
	}
	return 0, rows.Err()
}

// destinations proposes where the calls go to. Only the masked address is there to go by. Of several
// accounts that look the same, it is the one that was used last.
func (s *Server) destinations(ctx context.Context, v *Viewer, x *arrival, f *offline.File) error {
	g, err := s.sight(ctx, v)
	if err != nil {
		return err
	}
	var same []*account
	for _, a := range g.sorted {
		if a.user == x.Owner {
			x.Known = append(x.Known, choice{a.ID, a.Name})
			same = append(same, a)
		}
	}
	slices.SortStableFunc(same, func(a, b *account) int { return cmp.Compare(b.Seen, a.Seen) })
	index := map[string]*destination{}
	for _, a := range f.Accounts {
		d := &destination{Key: a.Key, Email: clip(a.Email, 100)}
		if i := slices.IndexFunc(same, func(k *account) bool { return k.Email == d.Email }); i >= 0 {
			d.To = same[i].ID
			same = slices.Delete(same, i, i+1)
		}
		index[a.Key], x.Accounts = d, append(x.Accounts, d)
	}
	for _, c := range f.Usage {
		if c.Acct == api.AcctAPIKey {
			continue
		}
		d := index[c.Acct]
		if d == nil {
			d = &destination{}
			if err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(unknown_to),0) FROM devices WHERE id=(SELECT id FROM (`+sameDevice+`))`, x.Owner, x.Device).Scan(&d.To); err != nil {
				return err
			}
			index[c.Acct], x.Accounts = d, append(x.Accounts, d)
		}
		d.Calls, d.Tokens = d.Calls+1, d.Tokens+c.Input+c.CacheRead+c.CacheWrite+c.Output
	}
	return nil
}

// sameDevice finds the device that a file comes from. An administrator may have given it another name
// since the last one.
const sameDevice = `SELECT device_id AS id,0 AS place,-i.id AS n FROM imports i WHERE user_id=?1 AND name=?2 AND device_id IS NOT NULL
	UNION ALL SELECT id,1,token IS NULL FROM devices WHERE user_id=?1 AND name=?2 ORDER BY place,n LIMIT 1`

// bring puts a file on record and counts what is new in it. It returns the models that nobody has used
// before.
func (s *Server) bring(tx *sql.Tx, x *arrival, f *offline.File, now int64) (id int64, models []string, err error) {
	var salt []byte
	if err := tx.QueryRow(`SELECT salt FROM users WHERE id=?`, x.Owner).Scan(&salt); errors.Is(err, sql.ErrNoRows) {
		return 0, nil, bad("用户不存在")
	} else if err != nil {
		return 0, nil, err
	}
	d := &device{user: x.Owner}
	var place, n int64
	err = tx.QueryRow(sameDevice, x.Owner, x.Device).Scan(&d.id, &place, &n)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`INSERT INTO devices(user_id,name,os,arch,created_at) VALUES(?,?,?,?,?) RETURNING id`, x.Owner, x.Device, x.OS, x.Arch, now).Scan(&d.id)
	}
	if err != nil {
		return 0, nil, err
	}
	var live bool // it reports as well, and says itself who is signed in
	if err := tx.QueryRow(`UPDATE devices SET version=iif(token IS NULL,?,version) WHERE id=? RETURNING token IS NOT NULL`, x.Version, d.id).Scan(&live); err != nil {
		return 0, nil, err
	}

	accts := map[string]int64{api.AcctAPIKey: acctByKey}
	for _, a := range x.Accounts {
		to := a.To
		switch {
		case to != 0:
			if err := must(tx.Exec(`INSERT INTO device_accounts SELECT ?,id,0,? FROM accounts WHERE id=? AND user_id=? ON CONFLICT DO UPDATE SET current=max(current,excluded.current)`, d.id, !live, to, x.Owner)); err != nil {
				return 0, nil, err
			}
		case a.Key != "":
			if to, err = s.newAccount(tx, d, salt, a.Email, !live, f.MadeAt); err != nil {
				return 0, nil, err
			}
		}
		accts[a.Key] = to
	}

	var quota []api.Reading // with our own accounts
	for _, q := range f.Quota {
		if to := accts[q.Acct]; to > 0 {
			q.Acct, q.At = strconv.FormatInt(to, 10), min(q.At, now)
			quota = append(quota, q)
		}
	}
	told, err := json.Marshal(quota)
	if err != nil {
		return 0, nil, err
	}
	if err := tx.QueryRow(`INSERT INTO imports(user_id,device_id,name,at,made_at,from_ts,to_ts,sum,quota) VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`,
		x.Owner, d.id, x.Device, now, f.MadeAt, f.From, f.To, f.Sum, string(told)).Scan(&id); err != nil {
		return 0, nil, err
	}
	put, err := tx.Prepare(`INSERT OR IGNORE INTO import_calls VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0)`)
	if err != nil {
		return 0, nil, err
	}
	defer put.Close()
	names, last := map[[2]string]string{}, map[int64]int64{}
	for _, c := range f.Usage {
		k := [2]string{c.Model, c.Label}
		model, known := names[k]
		if !known {
			var name string
			model, name = canonical(clip(c.Model, 80), clip(c.Label, 80))
			new, err := addModel(tx, model, name)
			if err != nil {
				return 0, nil, err
			}
			if names[k] = model; new {
				models = append(models, model)
			}
		}
		acct := accts[c.Acct]
		last[acct] = max(last[acct], c.TS)
		if _, err := put.Exec(id, offline.CallID(salt, c.ID), c.TS-c.TS%slot, acct, model, tierOf(c.Input+c.CacheRead+c.CacheWrite), appCode(c.App),
			c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking); err != nil {
			return 0, nil, err
		}
	}
	if err := countImport(tx, id); err != nil {
		return 0, nil, err
	}
	for acct, at := range last {
		if _, err := tx.Exec(`INSERT INTO last_call SELECT ?,?,? WHERE EXISTS(SELECT 1 FROM import_calls WHERE import_id=? AND account_id=? AND account_id>0 AND counted=1)
			ON CONFLICT DO UPDATE SET at=excluded.at WHERE excluded.at>at`, d.id, acct, min(at, now), id, acct); err != nil {
			return 0, nil, err
		}
	}
	return id, models, takeImported(tx, d.id, quota, now)
}

// newAccount makes one of which only the masked address is known. When a device reports an account that
// looks the same, it takes that over.
func (s *Server) newAccount(tx *sql.Tx, d *device, salt []byte, email string, current bool, seen int64) (int64, error) {
	for n := 0; ; n++ {
		key, taken := offline.AccountKey(salt, email, n), false
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE user_id=? AND key=?)`, d.user, key).Scan(&taken); err != nil {
			return 0, err
		}
		if taken {
			continue
		}
		id, err := s.storeAccount(tx, d, api.Account{Key: key, Email: email, Current: current}, seen)
		if err != nil {
			return 0, err
		}
		_, err = tx.Exec(`UPDATE device_accounts SET seen_at=0 WHERE device_id=? AND account_id=?`, d.id, id)
		return id, err
	}
}

// takeImported stores the readings of the quota that came with a file.
func takeImported(tx *sql.Tx, device int64, quota []api.Reading, now int64) error {
	accts := map[string]int64{}
	for _, q := range quota {
		accts[q.Acct], _ = strconv.ParseInt(q.Acct, 10, 64)
	}
	return takeReadings(tx, device, accts, quota, 0, now)
}

// countImport adds the calls of a file that are not in the usage yet.
func countImport(tx *sql.Tx, id int64) error {
	for _, q := range []string{
		`UPDATE import_calls SET counted=2 WHERE import_id=?1 AND counted=0 AND NOT EXISTS(SELECT 1 FROM seen s WHERE s.user_id=(SELECT user_id FROM imports WHERE id=?1) AND s.id=import_calls.id)`,
		`INSERT INTO seen SELECT i.user_id,c.id,c.app+iif(c.account_id=0,` + strconv.Itoa(unattributed) + `,0) FROM import_calls c JOIN imports i ON i.id=c.import_id WHERE c.import_id=?1 AND c.counted=2`,
		`INSERT INTO usage SELECT c.t,i.device_id,c.account_id,c.model,c.tier,c.app,count(*),sum(c.input),sum(c.cache_read),sum(c.cache_write),sum(c.output),sum(c.thinking)
			FROM import_calls c JOIN imports i ON i.id=c.import_id WHERE c.import_id=?1 AND c.counted=2 GROUP BY 1,2,3,4,5,6
			ON CONFLICT DO UPDATE SET calls=calls+excluded.calls, input=input+excluded.input, cache_read=cache_read+excluded.cache_read,
			cache_write=cache_write+excluded.cache_write, output=output+excluded.output, thinking=thinking+excluded.thinking`,
		`UPDATE import_calls SET counted=1 WHERE import_id=?1 AND counted=2`,
		`UPDATE imports SET (calls,tokens)=(SELECT count(*),coalesce(sum(input+cache_read+cache_write+output),0) FROM import_calls WHERE import_id=?1 AND counted=1) WHERE id=?1`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// outOfFiles is for a call that a device has reported itself. It stays in the usage from now on, whatever
// happens to the files that have it as well.
func outOfFiles(tx *sql.Tx, user int64, id []byte) error {
	for _, q := range []string{
		`UPDATE imports SET calls=calls-1, tokens=tokens-(c.input+c.cache_read+c.cache_write+c.output) FROM import_calls c
			WHERE c.import_id IN (SELECT id FROM imports WHERE user_id=?1) AND c.id=?2 AND c.counted=1 AND imports.id=c.import_id`,
		`DELETE FROM import_calls WHERE import_id IN (SELECT id FROM imports WHERE user_id=?1) AND id=?2`,
	} {
		if _, err := tx.Exec(q, user, id); err != nil {
			return err
		}
	}
	return nil
}

// worth sums up what is in the usage because of a file.
func (s *Server) worth(tx *sql.Tx, id int64, factor factors, all *sum) error {
	rows, err := tx.Query(`SELECT t,model,tier,count(*),sum(input),sum(cache_read),sum(cache_write),sum(output),sum(thinking) FROM import_calls WHERE import_id=? AND counted=1 GROUP BY 1,2,3`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c cell
		var at int64
		var tier int
		t := &c.tokens
		if err := rows.Scan(&at, &c.id, &tier, &t.Calls, &t.Input, &t.CacheRead, &t.CacheWrite, &t.Output, &t.Thinking); err != nil {
			return err
		}
		c.model = s.mainModel(c.id)
		p, priced := s.prices.at(c.model, at, tier)
		c.usd, c.factor, c.priced = p.cost(*t), factor.of(c.model), priced
		all.add(c)
	}
	return rows.Err()
}

// takeBack removes a file from the usage, as if it had never been imported. Calls that came in others,
// too, count for those from now on.
func takeBack(tx *sql.Tx, id, now int64) error {
	var user int64
	var device sql.NullInt64
	var told string
	err := tx.QueryRow(`SELECT user_id,device_id,quota FROM imports WHERE id=? AND undone_at=0`, id).Scan(&user, &device, &told)
	if errors.Is(err, sql.ErrNoRows) {
		return errMissing
	}
	if err != nil {
		return err
	}
	last, models := map[int64]int64{}, map[string]bool{} // when each account was used, and what was
	rows, err := tx.Query(`SELECT account_id,model,max(t) FROM import_calls WHERE import_id=? AND counted=1 GROUP BY 1,2`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var acct, t int64
		var model string
		if err := rows.Scan(&acct, &model, &t); err != nil {
			rows.Close()
			return err
		}
		last[acct], models[model] = max(last[acct], t), true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE imports SET undone_at=? WHERE id=?`, now, id); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE usage SET calls=usage.calls-x.calls, input=usage.input-x.input, cache_read=usage.cache_read-x.cache_read, cache_write=usage.cache_write-x.cache_write,
			output=usage.output-x.output, thinking=usage.thinking-x.thinking
			FROM (SELECT t,account_id,model,tier,app,count(*) calls,sum(input) input,sum(cache_read) cache_read,sum(cache_write) cache_write,sum(output) output,sum(thinking) thinking
				FROM import_calls WHERE import_id=?1 AND counted=1 GROUP BY 1,2,3,4,5) x
			WHERE usage.t=x.t AND usage.device_id=(SELECT device_id FROM imports WHERE id=?1) AND usage.account_id=x.account_id AND usage.model=x.model AND usage.tier=x.tier AND usage.app=x.app`,
		`DELETE FROM usage WHERE device_id=(SELECT device_id FROM imports WHERE id=?1) AND calls<=0`,
		`DELETE FROM seen WHERE user_id=(SELECT user_id FROM imports WHERE id=?1) AND id IN (SELECT id FROM import_calls WHERE import_id=?1 AND counted=1)`,
		`DELETE FROM import_calls WHERE import_id=?1`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	for acct, t := range last { // unless it was used later than that
		res, err := tx.Exec(`DELETE FROM last_call WHERE device_id=? AND account_id=? AND at<?`, device, acct, t+slot)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err := tx.Exec(`INSERT INTO last_call SELECT device_id,account_id,max(t) FROM usage WHERE device_id=? AND account_id=? AND account_id>0 GROUP BY 1,2`, device, acct); err != nil {
				return err
			}
		}
	}
	var quota []api.Reading
	if err := json.Unmarshal([]byte(told), &quota); err != nil {
		return err
	}
	for _, q := range quota {
		acct, _ := strconv.ParseInt(q.Acct, 10, 64)
		for _, x := range []string{`DELETE FROM quota WHERE account_id=?1 AND bucket=?2 AND at=?3`, `DELETE FROM held WHERE account_id=?1 AND bucket=?2 AND at=?3`, `DELETE FROM weeks WHERE account_id=?1 AND bucket=?2 AND at=?3`,
			`DELETE FROM levels WHERE account_id=?1 AND bucket=?2 AND at=?3`,
			`DELETE FROM resets WHERE bucket=?2 AND at=?3 AND ` + strings.Replace(members, "?", "?1", 1)} {
			if _, err := tx.Exec(x, acct, q.Bucket, q.At); err != nil {
				return err
			}
		}
	}
	if err := recount(tx, user, quota, now); err != nil {
		return err
	}
	for model := range models { // names that nobody else has used are not worth keeping
		if _, err := tx.Exec(`DELETE FROM models WHERE model=?1 AND NOT EXISTS(SELECT 1 FROM usage WHERE model=?1) AND NOT EXISTS(SELECT 1 FROM import_calls WHERE model=?1)`, model); err != nil {
			return err
		}
	}
	return nil
}

// recount lets the other files of a user stand in for one that was taken back.
func recount(tx *sql.Tx, user int64, gone []api.Reading, now int64) error {
	type file struct {
		id, device int64
		quota      []api.Reading
	}
	rows, err := tx.Query(`SELECT id,device_id,quota FROM imports WHERE user_id=? AND undone_at=0 AND device_id IS NOT NULL ORDER BY made_at,id`, user)
	if err != nil {
		return err
	}
	defer rows.Close()
	var files []file
	for rows.Next() {
		var f file
		var told string
		if err := rows.Scan(&f.id, &f.device, &told); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(told), &f.quota); err != nil {
			return err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range files {
		if err := countImport(tx, f.id); err != nil {
			return err
		}
		f.quota = slices.DeleteFunc(f.quota, func(q api.Reading) bool {
			return !slices.ContainsFunc(gone, func(x api.Reading) bool { return x.Acct == q.Acct })
		})
		if err := takeImported(tx, f.device, f.quota, now); err != nil {
			return err
		}
	}
	return nil
}

// tidy removes accounts from a device that only files have brought there, and the device if nothing else
// is known about it, once the last of its files was taken back.
func tidy(tx *sql.Tx, device int64) error {
	const unused = ` AND NOT EXISTS(SELECT 1 FROM usage WHERE device_id=?1`
	if _, err := tx.Exec(`DELETE FROM device_accounts WHERE device_id=?1 AND seen_at=0`+unused+` AND account_id=device_accounts.account_id)
		AND account_id NOT IN (SELECT c.account_id FROM import_calls c JOIN imports i ON i.id=c.import_id WHERE i.device_id=?1)`, device); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM devices WHERE id=?1 AND token IS NULL AND seen_at=0`+unused+`) AND NOT EXISTS(SELECT 1 FROM imports WHERE device_id=?1 AND undone_at=0)`, device); err != nil {
		return err
	}
	return forgetAccounts(tx)
}

// takeAllBack does that with all files of a device, whose data is about to be deleted.
func (s *Server) takeAllBack(tx *sql.Tx, device int64) error {
	for {
		var id int64
		err := tx.QueryRow(`SELECT id FROM imports WHERE device_id=? AND undone_at=0 LIMIT 1`, device).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			err = takeBack(tx, id, s.now().Unix())
		}
		if err != nil {
			return err
		}
	}
}

func (s *Server) undoImport(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var name string
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if err := takeBack(tx, pathID(r), s.now().Unix()); err != nil {
			return err
		}
		var device sql.NullInt64
		if err := tx.QueryRow(`SELECT name,device_id FROM imports WHERE id=?`, pathID(r)).Scan(&name, &device); err != nil || !device.Valid {
			return err
		}
		return tidy(tx, device.Int64)
	})
	if err != nil {
		return err
	}
	s.log.Printf("管理员 %s 撤销了设备「%s」的一次导入", v.Name, name)
	return done(w)
}

// listImports shows the latest files, also those that were taken back.
func (s *Server) listImports(w http.ResponseWriter, r *http.Request, _ *Viewer) error {
	type row struct {
		ID     int64  `json:"id"`
		User   string `json:"user"`
		Device string `json:"device"`
		At     int64  `json:"at"`
		MadeAt int64  `json:"made_at"`
		From   int64  `json:"from"`
		To     int64  `json:"to"`
		Calls  int64  `json:"calls"` // in the usage because of it, or until it was taken back
		Tokens int64  `json:"tokens"`
		Undone int64  `json:"undone_at,omitempty"`
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT i.id,u.username,coalesce(d.name,i.name),i.at,i.made_at,i.from_ts,i.to_ts,i.undone_at,i.calls,i.tokens
		FROM imports i JOIN users u ON u.id=i.user_id LEFT JOIN devices d ON d.id=i.device_id ORDER BY i.id DESC LIMIT 200`)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.User, &x.Device, &x.At, &x.MadeAt, &x.From, &x.To, &x.Undone, &x.Calls, &x.Tokens); err != nil {
			return err
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return reply(w, out)
}
