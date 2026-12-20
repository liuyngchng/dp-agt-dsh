package store

import (
    "testing"
)

func TestSessionKeyMigration(t *testing.T) {
    dir := t.TempDir()
    if err := InitCrypto(dir); err != nil { t.Fatal(err) }
    s, err := Open(dir)
    if err != nil { t.Fatal(err) }
    defer s.Close()

    if err := s.UpsertSessionByKey("s-1", "keyA"); err != nil { t.Fatal(err) }
    sess, _ := s.GetSessionByKey("keyA")
    if sess == nil || sess.SessionID != "s-1" { t.Fatalf("expected s-1, got %+v", sess) }

    // 新建时关闭旧 active
    if err := s.UpsertSessionByKey("s-2", "keyA"); err != nil { t.Fatal(err) }
    old, _ := s.GetSession("s-1")
    if old.Status != "closed" { t.Fatalf("expected closed, got %s", old.Status) }
    cur, _ := s.GetSessionByKey("keyA")
    if cur == nil || cur.SessionID != "s-2" { t.Fatalf("expected s-2, got %+v", cur) }

    // 空 session_key 不复用
    if _, err := s.GetSessionByKey(""); err != nil { t.Fatal(err) }
    if sess, _ := s.GetSessionByKey(""); sess != nil { t.Fatalf("expected nil for empty key") }
}
