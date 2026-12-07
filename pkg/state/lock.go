package state

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// lockLeasePrefix は state ロック用 Lease 名のプレフィックス
	lockLeasePrefix = "tazuna-lock-"
	// DefaultLockDuration は Lease の有効期間。保持者は duration/3 ごとに更新する。
	// 保持者が異常終了した場合、この時間が過ぎると別の apply が引き継げる。
	DefaultLockDuration = 60 * time.Second
)

// ErrLockLost は保持中のロックを失った (他者に奪われた・更新できなかった) ことを表す。
// Acquire が返す context の Cause として設定される。
var ErrLockLost = errors.New("state lock was lost")

// LockedError は他の holder がロックを保持しているため取得できなかったことを表す。
type LockedError struct {
	Manifest  string
	LeaseName string
	Holder    string
	ExpiresAt time.Time
}

func (e *LockedError) Error() string {
	return fmt.Sprintf(
		"state of manifest %q is locked by %q (lease %s/%s, expires at %s); another apply may be running. "+
			"wait for it to finish, or delete the lease if the holder is known to be gone",
		e.Manifest, e.Holder, TazunaNamespace, e.LeaseName, e.ExpiresAt.UTC().Format(time.RFC3339))
}

// LockLeaseName は manifest 名から state ロック用 Lease 名を生成する
func LockLeaseName(manifestName string) string {
	return lockLeasePrefix + manifestName
}

// Locker は manifest 単位の state ロックを Lease で取得する。
// 同じ manifest に対する同時 apply が state ConfigMap を後勝ちで上書きするのを防ぐ。
type Locker struct {
	client   client.Client
	logger   *slog.Logger
	holder   string
	duration time.Duration
	now      func() time.Time
}

// LockerOption は Locker の設定を変える
type LockerOption func(*Locker)

// WithLockHolder は holder identity を指定する (テスト用)
func WithLockHolder(holder string) LockerOption {
	return func(l *Locker) { l.holder = holder }
}

// WithLockDuration は Lease の有効期間を指定する (テスト用)
func WithLockDuration(d time.Duration) LockerOption {
	return func(l *Locker) { l.duration = d }
}

// WithLockClock は現在時刻の取得関数を指定する (テスト用)
func WithLockClock(now func() time.Time) LockerOption {
	return func(l *Locker) { l.now = now }
}

// NewLocker は Locker を生成する。holder identity は <hostname>/<pid>/<乱数> になる。
// logger は tazuna namespace の作成などのログに使う (nil ならログを捨てる)。
func NewLocker(c client.Client, logger *slog.Logger, opts ...LockerOption) *Locker {
	l := &Locker{
		client:   c,
		logger:   orDiscard(logger),
		holder:   defaultHolderIdentity(),
		duration: DefaultLockDuration,
		now:      time.Now,
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

func defaultHolderIdentity() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s/%d/%s", host, os.Getpid(), hex.EncodeToString(b))
}

// Holder は holder identity を返す
func (l *Locker) Holder() string {
	return l.holder
}

// Lock は取得済みの state ロック。Release で解放する。
type Lock struct {
	locker *Locker
	names  []string

	cancel   context.CancelCauseFunc
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// Acquire は manifestNames すべての state ロックを取得する。
// 1 つでも取得できなければ取得済みの分を解放してエラーを返す
// (他者が保持している場合は *LockedError)。
//
// 返す context はロックを失ったときに ErrLockLost を Cause として cancel される。
// ロックを失ったまま state を書かないよう、以降の処理はこの context で行うこと。
func (l *Locker) Acquire(ctx context.Context, manifestNames []string) (*Lock, context.Context, error) {
	names := uniqueSorted(manifestNames)
	lockCtx, cancel := context.WithCancelCause(ctx)
	lock := &Lock{
		locker: l,
		cancel: cancel,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}

	if len(names) > 0 {
		if err := EnsureNamespace(ctx, l.client, l.logger); err != nil {
			cancel(nil)
			return nil, nil, errors.Wrapf(err, "failed to ensure %s namespace before locking state", TazunaNamespace)
		}
	}

	for _, name := range names {
		if err := l.acquireOne(ctx, name); err != nil {
			if relErr := lock.releaseLeases(context.WithoutCancel(ctx)); relErr != nil {
				err = errors.WithSecondaryError(err, relErr)
			}
			cancel(nil)
			return nil, nil, err
		}
		lock.names = append(lock.names, name)
	}

	go lock.renewLoop(lockCtx)
	return lock, lockCtx, nil
}

func (l *Locker) acquireOne(ctx context.Context, manifestName string) error {
	leaseName := LockLeaseName(manifestName)
	key := types.NamespacedName{Namespace: TazunaNamespace, Name: leaseName}

	// Create と Update の競合に負けた場合は状態を読み直して判定し直す。
	// 他者が取得に成功していれば次の周回で LockedError になる。
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lease := &coordinationv1.Lease{}
		err := l.client.Get(ctx, key, lease)
		if apierrors.IsNotFound(err) {
			lease = &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{Name: leaseName, Namespace: TazunaNamespace},
			}
			l.fillSpec(lease, true)
			err := l.client.Create(ctx, lease)
			if err == nil {
				return nil
			}
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			return errors.Wrapf(err, "failed to create state lock lease %s", leaseName)
		}
		if err != nil {
			return errors.Wrapf(err, "failed to get state lock lease %s", leaseName)
		}

		holder := ptrValue(lease.Spec.HolderIdentity)
		if holder != "" && holder != l.holder {
			expiresAt, ok := l.expiresAt(lease)
			if ok && l.now().Before(expiresAt) {
				return &LockedError{Manifest: manifestName, LeaseName: leaseName, Holder: holder, ExpiresAt: expiresAt}
			}
		}

		l.fillSpec(lease, holder != l.holder)
		err = l.client.Update(ctx, lease)
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			continue
		}
		return errors.Wrapf(err, "failed to update state lock lease %s", leaseName)
	}
	return errors.Errorf("failed to acquire state lock lease %s: too many conflicts", leaseName)
}

// expiresAt は Lease の有効期限を返す。renewTime が無ければ false (期限切れ扱い)。
func (l *Locker) expiresAt(lease *coordinationv1.Lease) (time.Time, bool) {
	base := lease.Spec.RenewTime
	if base == nil {
		base = lease.Spec.AcquireTime
	}
	if base == nil {
		return time.Time{}, false
	}
	d := l.duration
	if lease.Spec.LeaseDurationSeconds != nil {
		d = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
	}
	return base.Add(d), true
}

func (l *Locker) fillSpec(lease *coordinationv1.Lease, newHolder bool) {
	now := metav1.NewMicroTime(l.now())
	holder := l.holder
	seconds := int32((l.duration + time.Second - 1) / time.Second)
	lease.Spec.HolderIdentity = &holder
	lease.Spec.LeaseDurationSeconds = &seconds
	lease.Spec.RenewTime = &now
	if newHolder || lease.Spec.AcquireTime == nil {
		lease.Spec.AcquireTime = &now
	}
}

// renewLoop は duration/3 ごとに Lease を更新する。
// 他者に奪われた・削除された場合、または duration の間更新に成功しなかった場合は
// ErrLockLost で context を cancel する。
func (lk *Lock) renewLoop(ctx context.Context) {
	defer close(lk.done)
	if len(lk.names) == 0 {
		<-lk.stop
		return
	}

	l := lk.locker
	interval := l.duration / 3
	if interval <= 0 {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastRenewed := l.now()

	for {
		select {
		case <-lk.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		var transient error
		for _, name := range lk.names {
			lost, err := l.renewOne(ctx, name)
			if lost != nil {
				lk.cancel(lockLost(lost))
				return
			}
			if err != nil && transient == nil {
				transient = err
			}
		}
		if transient == nil {
			lastRenewed = l.now()
			continue
		}
		if l.now().Sub(lastRenewed) >= l.duration {
			lk.cancel(lockLost(errors.Wrap(transient, "failed to renew state lock before it expired")))
			return
		}
	}
}

// renewOne は 1 件の Lease を更新する。ロックを失っていれば lost を返す。
// API エラーなど再試行で回復しうるものは err で返す。
func (l *Locker) renewOne(ctx context.Context, manifestName string) (lost error, err error) {
	leaseName := LockLeaseName(manifestName)
	lease := &coordinationv1.Lease{}
	if err := l.client.Get(ctx, types.NamespacedName{Namespace: TazunaNamespace, Name: leaseName}, lease); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.Newf("state lock lease %s was deleted", leaseName), nil
		}
		return nil, err
	}
	if holder := ptrValue(lease.Spec.HolderIdentity); holder != l.holder {
		return errors.Newf("state lock lease %s was taken over by %q", leaseName, holder), nil
	}
	l.fillSpec(lease, false)
	if err := l.client.Update(ctx, lease); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.Newf("state lock lease %s was deleted", leaseName), nil
		}
		// Conflict は他者の書き込みの可能性があるため、次の周回で holder を確かめ直す
		return nil, err
	}
	return nil, nil
}

// Release は renew を止め、自分が保持している Lease を削除する。
// 他者に奪われた Lease は削除しない。呼び出し側は cancel されない context を渡すこと。
func (lk *Lock) Release(ctx context.Context) error {
	if lk == nil {
		return nil
	}
	lk.stopOnce.Do(func() { close(lk.stop) })
	<-lk.done
	err := lk.releaseLeases(ctx)
	lk.cancel(nil)
	return err
}

func (lk *Lock) releaseLeases(ctx context.Context) error {
	var errs []error
	for _, name := range lk.names {
		if err := lk.locker.releaseOne(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (l *Locker) releaseOne(ctx context.Context, manifestName string) error {
	leaseName := LockLeaseName(manifestName)
	lease := &coordinationv1.Lease{}
	if err := l.client.Get(ctx, types.NamespacedName{Namespace: TazunaNamespace, Name: leaseName}, lease); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err, "failed to get state lock lease %s for release", leaseName)
	}
	if ptrValue(lease.Spec.HolderIdentity) != l.holder {
		return nil
	}
	uid := lease.UID
	rv := lease.ResourceVersion
	err := l.client.Delete(ctx, lease, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return errors.Wrapf(err, "failed to delete state lock lease %s", leaseName)
	}
	return nil
}

// lockLost は cause を ErrLockLost として識別できるようにする。
// 標準の errors.Is と cockroachdb/errors.Is のどちらからも辿れるよう %w を 2 つ使う。
func lockLost(cause error) error {
	return fmt.Errorf("%w: %w", ErrLockLost, cause)
}

func uniqueSorted(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func ptrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
