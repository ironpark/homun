package shop

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestGeneratedGenericPageAndEvent(t *testing.T) {
	lo := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	hi := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)

	homun.Check(t, func(t *homun.T) {
		page := t.Draw("page", DefaultPageGens(DefaultLineItemGens().Gen()).Gen())
		if len(page.Items) > 5 || page.Total < 0 || page.Total > 100 {
			t.Fatalf("unexpected page: %+v", page)
		}
		ev := t.Draw("event", DefaultEventGens().Gen())
		if ev.CreatedAt.Before(lo) || ev.CreatedAt.After(hi) {
			t.Fatalf("event time %v out of [%v, %v]", ev.CreatedAt, lo, hi)
		}
	}, homun.WithChecks(50), homun.WithPropID("examples_codegen_page_event"))
}

type repoModel map[string][]byte
type repoSpec struct{}

func (repoSpec) InitSUT() Repository[string, []byte] { return NewMemRepository[string, []byte]() }
func (repoSpec) InitModel() repoModel                { return make(repoModel) }
func (repoSpec) ModelPut(m *repoModel, args RepositoryPutArgs[string, []byte], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	(*m)[args.K] = slices.Clone(args.V)
	return nil
}
func (repoSpec) ModelGet(m *repoModel, args RepositoryGetArgs[string, []byte], gotRes0 []byte, gotRes1 bool) error {
	want, ok := (*m)[args.K]
	if gotRes1 != ok || !bytes.Equal(gotRes0, want) {
		return fmt.Errorf("Get(%q) got=(%x,%v) want=(%x,%v)", args.K, gotRes0, gotRes1, want, ok)
	}
	return nil
}
func (repoSpec) ModelDelete(m *repoModel, args RepositoryDeleteArgs[string, []byte]) error {
	delete(*m, args.K)
	return nil
}

func TestGeneratedGenericRepositoryParallel(t *testing.T) {
	suite := NewRepositorySuite[string, []byte, repoModel](
		repoSpec{},
		gen.OneOf("a", "b", "c"),
		gen.Bytes(0, 8),
	).WithCloneV(slices.Clone).MaxSteps(20)

	stateful.Run(t, suite.Config(), homun.WithChecks(30), homun.WithPropID("examples_codegen_repo_seq"))

	pCfg := suite.ParallelConfig(func(m repoModel) repoModel {
		cp := make(repoModel, len(m))
		for k, v := range m {
			cp[k] = slices.Clone(v)
		}
		return cp
	})
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 2
	pCfg.MaxParallelSteps = 3
	pCfg.EqualModel = func(a, b repoModel) bool {
		return maps.EqualFunc(a, b, bytes.Equal)
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(20), homun.WithPropID("examples_codegen_repo_par"))
}

type blobModel map[string][]byte
type blobSpec struct{}

func (blobSpec) InitSUT() BlobStore   { return NewMemBlobStore() }
func (blobSpec) InitModel() blobModel { return make(blobModel) }
func (blobSpec) ModelPut(m *blobModel, args BlobStorePutArgs, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	br := args.Body.(*bytes.Reader)
	raw := make([]byte, br.Size())
	_, _ = br.ReadAt(raw, 0)
	(*m)[args.Key] = raw
	return nil
}
func (blobSpec) ModelGet(m *blobModel, args BlobStoreGetArgs, gotRes0 []byte, gotRes1 bool) error {
	want, ok := (*m)[args.Key]
	if gotRes1 != ok || !bytes.Equal(gotRes0, want) {
		return fmt.Errorf("Get(%q) got=(%x,%v) want=(%x,%v)", args.Key, gotRes0, gotRes1, want, ok)
	}
	return nil
}

func TestGeneratedBlobStoreCustomArgsAndPrepare(t *testing.T) {
	genPut := func(blobModel) homun.Gen[BlobStorePutArgs] {
		return homun.Custom(func(s *homun.Source) BlobStorePutArgs {
			return BlobStorePutArgs{
				Key:  s.Draw(gen.OneOf("k1", "k2")),
				Body: bytes.NewReader(s.Draw(gen.Bytes(1, 8))),
			}
		})
	}
	suite := NewBlobStoreSuite[blobModel](blobSpec{}, genPut).
		PreparePut(func(args BlobStorePutArgs) BlobStorePutArgs {
			br := args.Body.(*bytes.Reader)
			raw := make([]byte, br.Size())
			_, _ = br.ReadAt(raw, 0)
			args.Body = bytes.NewReader(raw)
			return args
		}).
		WithGetArgs(func(blobModel) homun.Gen[BlobStoreGetArgs] {
			return gen.OneOf("k1", "k2").Map(func(k string) BlobStoreGetArgs { return BlobStoreGetArgs{Key: k} })
		}).
		MaxSteps(15)

	pCfg := suite.ParallelConfig(func(m blobModel) blobModel {
		cp := make(blobModel, len(m))
		for k, v := range m {
			cp[k] = bytes.Clone(v)
		}
		return cp
	})
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 2
	pCfg.MaxParallelSteps = 3
	pCfg.ParallelRetries = 3
	pCfg.EqualModel = func(a, b blobModel) bool {
		return maps.EqualFunc(a, b, bytes.Equal)
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(20), homun.WithPropID("examples_codegen_blob_par"))
}
