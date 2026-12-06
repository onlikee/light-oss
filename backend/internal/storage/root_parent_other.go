//go:build !linux

package storage

func (s *LocalStorage) syncRootParent(_, parent string) error {
	return s.syncDirectory(parent)
}
