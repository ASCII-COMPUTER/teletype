package cloud

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// BackupInfo is one stored backup.
type BackupInfo struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"` // unix seconds
	Node      string `json:"node"`      // the member that uploaded it (not in a restore's listing)
	Entries   int64  `json:"entries"`
	Digest    string `json:"digest"` // not in a restore's listing
}

// Backups is the network's backups and the cloud's limits.
type Backups struct {
	VaultID    string       `json:"vaultId"` // "" when backups are off
	Backups    []BackupInfo `json:"backups"` // newest first
	Keep       int          `json:"keep"`
	QuotaBytes int64        `json:"quotaBytes"`
	MaxBytes   int64        `json:"maxBytes"`
	UsedBytes  int64        `json:"usedBytes"`
}

// BackupMeta goes in front of an uploaded snapshot, in the clear.
type BackupMeta struct {
	VaultID string `json:"vaultId"`
	Entries int64  `json:"entries"`
	Digest  string `json:"digest"`
}

// Backups lists the network's backups.
func (c *Client) Backups(ctx context.Context) (*Backups, error) {
	var out Backups
	if err := c.do(ctx, http.MethodGet, c.networkPath("/backups"), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetVault points the network's backups at a vault (from a recovery code). replace
// lets it replace a vault under another code, deleting that vault's backups.
func (c *Client) SetVault(ctx context.Context, vaultID, authHash string, replace bool) (replaced bool, err error) {
	var out struct {
		Replaced bool `json:"replaced"`
	}
	in := map[string]any{"vaultId": vaultID, "authHash": authHash}
	if replace {
		in["replace"] = true
	}
	if err := c.do(ctx, http.MethodPut, c.networkPath("/backups/vault"), in, &out); err != nil {
		return false, err
	}
	return out.Replaced, nil
}

// DeleteBackups turns the network's backups off and deletes them.
func (c *Client) DeleteBackups(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, c.networkPath("/backups"), nil, nil)
}

// UploadBackup stores a sealed snapshot. The body is a 4-byte big-endian length, the
// metadata as JSON, then the snapshot; it's signed as a whole.
func (c *Client) UploadBackup(ctx context.Context, meta BackupMeta, sealed []byte) (*BackupInfo, error) {
	head, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	body := make([]byte, 4, 4+len(head)+len(sealed))
	binary.BigEndian.PutUint32(body, uint32(len(head)))
	body = append(append(body, head...), sealed...)
	var out BackupInfo
	if err := c.send(ctx, http.MethodPost, c.networkPath("/backups"), body, "application/octet-stream", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// VaultClient reads a vault's backups with the restore token from a recovery code. It
// needs no node: a restore works when every member is gone.
type VaultClient struct {
	// Base is the relay URL, as for Client.
	Base    string
	VaultID string
	Token   string
	HTTP    *http.Client
}

func (v *VaultClient) get(ctx context.Context, path string) (*http.Response, error) {
	full, err := (&Client{Base: v.Base}).url(PathPrefix + "vaults/" + url.PathEscape(v.VaultID) + "/backups" + path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+v.Token)
	hc := v.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Code == "" && e.Message == "" {
			e.Message = fmt.Sprintf("cloud: %s", res.Status)
		}
		return nil, &Error{Status: res.StatusCode, Code: e.Code, Message: e.Message}
	}
	return res, nil
}

// List returns the vault's backups, newest first.
func (v *VaultClient) List(ctx context.Context) ([]BackupInfo, error) {
	res, err := v.get(ctx, "")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out struct {
		Backups []BackupInfo `json:"backups"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("cloud: bad response: %w", err)
	}
	return out.Backups, nil
}

// Download returns one backup's ciphertext, at most max bytes.
func (v *VaultClient) Download(ctx context.Context, name string, max int64) ([]byte, error) {
	res, err := v.get(ctx, "/"+url.PathEscape(name))
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("backup %s is larger than %d bytes", name, max)
	}
	return data, nil
}
