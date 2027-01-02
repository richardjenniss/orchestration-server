package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"golang.org/x/crypto/argon2"
)

// sealedBackup is a settings backup that is encrypted with a password. Only
// this kind contains the BitLocker keys, the TPMs of VMs and the passwords of
// remote terminals and switches.
type sealedBackup struct {
	Format string `json:"format"`
	Salt   []byte `json:"salt"`
	Nonce  []byte `json:"nonce"`
	Data   []byte `json:"data"`
}

const sealedFormat = "orchestration-backup-aes256gcm-argon2id"

var errBackupPassword = errors.New("this backup is protected with a password, and the password is missing or wrong")

func backupCipher(password string, salt []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(argon2.IDKey([]byte(password), salt, 3, 64<<10, 4, 32))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func sealBackup(plain []byte, password string) ([]byte, error) {
	s := sealedBackup{Format: sealedFormat, Salt: make([]byte, 16), Nonce: make([]byte, 12)}
	rand.Read(s.Salt)
	rand.Read(s.Nonce)
	a, err := backupCipher(password, s.Salt)
	if err != nil {
		return nil, err
	}
	s.Data = a.Seal(nil, s.Nonce, plain, []byte(sealedFormat))
	return json.Marshal(s)
}

// openBackup returns the plain backup. A protected one comes together with its
// password, as {"password": ..., "backup": ...}.
func openBackup(b []byte) ([]byte, error) {
	var in struct {
		Password string        `json:"password"`
		Backup   *sealedBackup `json:"backup"`
		Format   string        `json:"format"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	if in.Format == sealedFormat { // the file alone
		return nil, errBackupPassword
	}
	if in.Backup == nil {
		return b, nil
	}
	if in.Backup.Format != sealedFormat || len(in.Backup.Nonce) != 12 {
		return nil, errors.New("it has an unknown format")
	}
	a, err := backupCipher(in.Password, in.Backup.Salt)
	if err != nil {
		return nil, err
	}
	plain, err := a.Open(nil, in.Backup.Nonce, in.Backup.Data, []byte(sealedFormat))
	if err != nil {
		return nil, errBackupPassword
	}
	return plain, nil
}

// settingsBackup is everything that is saved on this server. With a password it
// is encrypted, and only then complete.
func (s *Server) settingsBackup(password string) ([]byte, error) {
	st := *s.store.Get()
	st.PowerCut, st.Logbook = nil, s.maint.log.all()
	if password == "" {
		st.BitLocker, st.TPMKey = nil, nil
		st.withoutServiceSecrets()
		st.Desktops = withoutPasswords(st.Desktops)
		st.Clients = withoutTPMs(st.Clients)
		if st.Host != nil {
			st.Host = withoutTPMs([]*Client{st.Host})[0]
			if st.Host.Inventory != nil {
				st.Host.Inventory, _ = withoutKey(st.Host.Inventory)
			}
		}
		st.Switches = withoutSwitchSecrets(st.Switches)
		st.UPS, st.Probes = withoutUPSSecrets(st.UPS), withoutProbeSecrets(st.Probes)
		st.Notify = st.Notify.withoutSecrets()
		st.Members = withoutBadges(st.Members)
		for i, c := range st.Clients {
			if c.Inventory != nil { // the clients send their product keys again
				x := *c
				x.Inventory, _ = withoutKey(c.Inventory)
				st.Clients[i] = &x
			}
		}
	}
	b, err := json.MarshalIndent(st, "", " ")
	if err == nil && password != "" {
		b, err = sealBackup(b, password)
	}
	return b, err
}

func (s *Server) sendBackup(w http.ResponseWriter, password string) {
	b, err := s.settingsBackup(password)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="orchestration-backup-`+time.Now().Format("2006-01-02")+`.json"`)
	w.Write(b)
}
