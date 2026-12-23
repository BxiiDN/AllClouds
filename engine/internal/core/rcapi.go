package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/rc"
)

// toParams converts any JSON-able value into rc.Params.
func toParams(v any) (rc.Params, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := rc.Params{}
	err = json.Unmarshal(b, &out)
	return out, err
}

func optString(in rc.Params, key string) string {
	s, _ := in.GetString(key)
	return s
}

func optBool(in rc.Params, key string, def bool) bool {
	b, err := in.GetBool(key)
	if err != nil {
		return def
	}
	return b
}

// RegisterRC adds the allcloud/* methods to the rclone remote control API.
// The rc server only listens on 127.0.0.1 and requires authentication.
// shutdown is called by allcloud/shutdown.
func RegisterRC(m *Manager, shutdown func()) {
	add := func(path, title string, fn rc.Func) {
		rc.Add(rc.Call{Path: path, Title: title, Fn: fn})
	}
	add("allcloud/status", "Accounts, drives, capacity and live statistics.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		return toParams(m.Status())
	})
	add("allcloud/letters", "Free drive letters.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		return rc.Params{"letters": FreeLetters()}, nil
	})
	add("allcloud/account/add", "Add a cloud account (provider=drive with token, or terabox with cookie).", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		provider, err := in.GetString("provider")
		if err != nil {
			return nil, err
		}
		params := map[string]string{}
		for _, k := range []string{"token", "cookie", "client_id", "client_secret"} {
			if v := optString(in, k); v != "" {
				params[k] = v
			}
		}
		// output of "allcloud-engine authorize drive": an encoded config blob
		if blob := optString(in, "authblob"); blob != "" {
			m := configmap.Simple{}
			if err := m.Decode(strings.TrimSpace(blob)); err != nil {
				return nil, fmt.Errorf("invalid sign-in result: %w", err)
			}
			for _, k := range []string{"token", "client_id", "client_secret"} {
				if m[k] != "" {
					params[k] = m[k]
				}
			}
		}
		a, err := m.AddAccount(provider, optString(in, "label"), params)
		if err != nil {
			return nil, err
		}
		return toParams(a)
	})
	add("allcloud/account/reauth", "Sign in again to an existing account (token, cookie or authblob).", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		params := map[string]string{}
		for _, k := range []string{"token", "cookie", "client_id", "client_secret"} {
			if v := optString(in, k); v != "" {
				params[k] = v
			}
		}
		if blob := optString(in, "authblob"); blob != "" {
			cm := configmap.Simple{}
			if err := cm.Decode(strings.TrimSpace(blob)); err != nil {
				return nil, fmt.Errorf("invalid sign-in result: %w", err)
			}
			for _, k := range []string{"token", "client_id", "client_secret"} {
				if cm[k] != "" {
					params[k] = cm[k]
				}
			}
		}
		return nil, m.ReauthAccount(id, params)
	})
	add("allcloud/account/rename", "Rename an account.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.RenameAccount(id, optString(in, "label"))
	})
	add("allcloud/account/remove", "Forget an account (cloud data is kept).", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.RemoveAccount(id)
	})
	add("allcloud/drive/create", "Create a Cloud SSD drive.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		var accounts []string
		if err := in.GetStruct("accounts", &accounts); err != nil {
			return nil, err
		}
		bs, _ := in.GetInt64("blockSizeMiB")
		d, err := m.CreateDrive(optString(in, "name"), optString(in, "letter"), accounts, bs<<20, optBool(in, "autoMount", true))
		if err != nil {
			return nil, err
		}
		if optBool(in, "mount", true) {
			if err := m.Mount(d.ID); err != nil {
				return nil, err
			}
		}
		return toParams(d)
	})
	add("allcloud/drive/discover", "Drives stored in the connected accounts that are not attached on this PC.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		return toParams(map[string]any{"drives": m.Discover(ctx)})
	})
	add("allcloud/drive/attach", "Attach an existing cloud drive (from discover).", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		var accounts []string
		_ = in.GetStruct("accounts", &accounts)
		d, err := m.AttachDrive(id, optString(in, "name"), optString(in, "letter"), accounts)
		if err != nil {
			return nil, err
		}
		if err := m.Mount(d.ID); err != nil {
			return nil, err
		}
		return toParams(d)
	})
	add("allcloud/drive/update", "Rename a drive, change its letter or auto-mount.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.UpdateDrive(id, optString(in, "name"), optString(in, "letter"), optBool(in, "autoMount", true))
	})
	add("allcloud/drive/mount", "Mount a drive.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.Mount(id)
	})
	add("allcloud/drive/unmount", "Safely unmount a drive (uploads pending data).", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.Unmount(id)
	})
	add("allcloud/drive/delete", "Remove a drive; purge=true also deletes its data in the cloud.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		return nil, m.DeleteDrive(id, optBool(in, "purge", false))
	})
	add("allcloud/drive/sync", "Upload all pending writes of a drive now.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		b, err := m.Drive(id)
		if err != nil {
			return nil, err
		}
		return nil, b.Sync(ctx)
	})
	add("allcloud/drive/prefetch", "Load the recorded start-up reads of a game folder into RAM.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		p, err := in.GetString("path")
		if err != nil {
			return nil, err
		}
		b, err := m.Drive(id)
		if err != nil {
			return nil, err
		}
		n, err := b.Prefetch(p)
		if err != nil {
			return nil, err
		}
		return rc.Params{"bytes": n}, nil
	})
	add("allcloud/drive/traces", "Recorded access traces per application folder.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		id, err := in.GetString("id")
		if err != nil {
			return nil, err
		}
		b, err := m.Drive(id)
		if err != nil {
			return nil, err
		}
		return toParams(map[string]any{"traces": b.TraceInfo()})
	})
	add("allcloud/settings/set", "Change performance mode, tuning and bandwidth limits.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		var s Settings
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, err
		}
		return nil, m.SetSettings(s)
	})
	add("allcloud/shutdown", "Safely unmount everything and stop the engine.", func(ctx context.Context, in rc.Params) (rc.Params, error) {
		if shutdown == nil {
			return nil, errors.New("not supported")
		}
		go shutdown()
		return nil, nil
	})
}
