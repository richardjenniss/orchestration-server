package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The contents of the virtual TPMs. BitLocker in a VM keeps its key there, so
// they are only saved encrypted, with State.TPMKey. That protects what leaves
// this server, backups of drives above all, but not from somebody who has the
// server's own drive, because the key is on it too.

var errTPMKey = errors.New("the contents of this TPM can't be read, because another server encrypted them")

func tpmCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errTPMKey
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func (s *State) sealTPM(plain []byte) ([]byte, error) {
	if len(s.TPMKey) == 0 {
		s.TPMKey = make([]byte, 32)
		rand.Read(s.TPMKey)
	}
	a, err := tpmCipher(s.TPMKey)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	rand.Read(nonce)
	return a.Seal(nonce, nonce, plain, nil), nil
}

// openTPM returns nothing for a VM that has no TPM yet.
func (s *State) openTPM(sealed []byte) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, nil
	}
	a, err := tpmCipher(s.TPMKey)
	if err != nil || len(sealed) < a.NonceSize() {
		return nil, errTPMKey
	}
	b, err := a.Open(nil, sealed[:a.NonceSize()], sealed[a.NonceSize():], nil)
	if err != nil {
		return nil, errTPMKey
	}
	return b, nil
}

// vars are the UEFI variables for the firmware that the VM starts with.
func (r vmRef) vars(secure bool) *[]byte {
	if secure {
		return r.SecureNVRAM
	}
	return r.NVRAM
}

// maxTPM is far more than swtpm needs.
const maxTPM = 1 << 20

// saveVMStore keeps what a client sent about one of its VMs.
func (s *Server) saveVMStore(id int, x *proto.VMStore) {
	if len(x.NVRAM) > 1<<20 || len(x.TPM) > maxTPM {
		return
	}
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.vm(x.VM) == nil {
		return
	}
	r := c.vm(x.VM)
	if len(x.NVRAM) > 0 && bytes.Equal(*r.vars(x.SecureBoot), x.NVRAM) {
		x.NVRAM = nil
	}
	if old, err := st.openTPM(*r.TPM); err == nil && bytes.Equal(old, x.TPM) {
		x.TPM = nil
	}
	if len(x.NVRAM) == 0 && len(x.TPM) == 0 {
		return
	}
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.vm(x.VM) == nil {
			return nil
		}
		r := c.vm(x.VM)
		if len(x.NVRAM) > 0 {
			*r.vars(x.SecureBoot) = x.NVRAM
		}
		if len(x.TPM) > 0 {
			b, err := st.sealTPM(x.TPM)
			if err != nil {
				return err
			}
			*r.TPM = b
		}
		return nil
	})
	if err != nil {
		s.events.add(s.ctx, id, "Save UEFI settings and TPM of a VM", err)
	}
}

// checkSecurity checks the TPM and Secure Boot of a VM, or of a profile without a client.
func (s *State) checkSecurity(c *Client, v *proto.VMConfig) error {
	if v.TPM != "" && v.TPM != proto.TPMVirtual && v.TPM != proto.TPMHost {
		return errors.New("unknown kind of TPM")
	}
	if v.Firmware != "uefi" && (v.TPM != "" || v.SecureBoot) {
		return errors.New("a TPM and Secure Boot need a VM with UEFI")
	}
	if c != nil && v.TPM == proto.TPMHost {
		return s.checkHostTPM(c)
	}
	return nil
}

// checkHostTPM tells why a VM can't have the client's own TPM. A VM can clear it,
// and then only the recovery keys open the client's drives.
func (s *State) checkHostTPM(c *Client) error {
	if c.Inventory == nil || !slices.ContainsFunc(c.Inventory.Devices, func(d proto.Device) bool { return d.Bus == "other" && d.ID == "tpm0" }) {
		return errors.New("this client has no TPM, or it is turned off in its BIOS setup")
	}
	for _, d := range c.Inventory.Disks {
		for _, p := range d.Partitions {
			if p.BitLocker != nil && !p.BitLocker.ClearKey && len(p.BitLocker.KeyIDs) == 0 {
				return errors.New("BitLocker on " + p.Name + " of " + diskName(d) + " has no recovery key. Make one in Windows first and save it here, because a VM with the client's own TPM can make it necessary")
			}
			if p.BitLocker != nil && !p.BitLocker.ClearKey && s.bitLockerKey(p) == nil {
				return errors.New("save the BitLocker recovery key of " + p.Name + " on " + diskName(d) + " first, under Hardware. A VM with the client's own TPM can make that key necessary")
			}
		}
	}
	return nil
}

// withoutTPMs is a list of clients for a settings backup without a password.
func withoutTPMs(l []*Client) []*Client {
	l = slices.Clone(l)
	for i, c := range l {
		x := *c
		x.TPM, x.TPMBack, x.MoreVMs = nil, nil, slices.Clone(c.MoreVMs)
		for j, v := range x.MoreVMs {
			y := *v
			y.TPM = nil
			x.MoreVMs[j] = &y
		}
		l[i] = &x
	}
	return l
}

// keepTPMs takes over the contents that old has for the same VMs. A backup lacks
// them without a password, and otherwise they are older than the VM's drives.
func (s *State) keepTPMs(old *State) {
	if len(s.TPMKey) == 0 {
		s.TPMKey = old.TPMKey
	}
	for _, c := range s.Clients {
		c.TPMBack = nil
		o := old.client(c.ID)
		if o == nil || !bytes.Equal(s.TPMKey, old.TPMKey) {
			continue
		}
		for _, r := range c.vms() {
			if x := o.vm(r.ID); x != nil && x.Config.UUID == r.Config.UUID && len(*x.TPM) > 0 {
				*r.TPM = *x.TPM
			}
		}
	}
}

// ---- in backups of drives ----

// tpmBack is a TPM from a backup, until the drive is restored too.
type tpmBack struct {
	Job  string `json:"job"`
	VM   string `json:"vm"`
	Data []byte `json:"data"`
}

// tpmVM is the VM whose TPM belongs to a drive in a backup or restore: the one
// with that disk or, for a whole drive of the client, the only one that has it.
func (c *Client) tpmVM(drive string) *vmRef {
	if ctOfDrive(drive) != "" {
		return nil
	}
	if vm, _, ok := splitVMDisk(drive); ok {
		if r := c.vm(vm); r != nil && r.Config.TPM == proto.TPMVirtual {
			return r
		}
		return nil
	}
	var found *vmRef
	for _, r := range c.vms() {
		if r.Config.TPM == proto.TPMVirtual && slices.ContainsFunc(r.Config.Disks, func(d proto.VMDisk) bool { return d.Kind == proto.DiskDrive && d.Path == drive }) {
			if found != nil {
				return nil
			}
			found = &r
		}
	}
	return found
}

// tpmFromBackup reads the TPM out of the description of a backup.
func (s *Server) tpmFromBackup(st *State, id int, t BackupTarget, file string) ([]byte, error) {
	var sealed []byte
	if t.storage != nil {
		root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, t.storage.ID))
		if err != nil {
			return nil, err
		}
		defer root.Close()
		f, err := image.Read(root, file)
		if err != nil {
			return nil, err
		}
		sealed = f.TPM
	} else {
		l, err := s.findBackups(id, t)
		if err != nil {
			return nil, err
		}
		for _, f := range l {
			if f.Path == filepath.ToSlash(file) {
				sealed = f.TPM
			}
		}
	}
	if len(sealed) == 0 {
		return nil, errors.New("there is no TPM in this backup")
	}
	if _, err := st.openTPM(sealed); err != nil {
		return nil, errors.New("the TPM in this backup can't be restored here, because another server made the backup. Restore the drive without it")
	}
	return sealed, nil
}

// restoreTPM gives the VM its TPM back once its drive is restored.
func (c *Client) restoreTPM(r *JobRecord) {
	b := c.TPMBack
	if b == nil || b.Job != r.ID {
		return
	}
	c.TPMBack = nil
	if x := c.vm(b.VM); x != nil && r.State == proto.JobPassed {
		*x.TPM = b.Data
	}
}
