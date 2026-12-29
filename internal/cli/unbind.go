package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

// Resolve the target and capture the local preconditions before prompting.
// A stale confirmation must not follow a reused bridge to a new pairing.
func unbind(ctx context.Context, root string, v invocation, in io.Reader, progress io.Writer, interactive bool) (control.Envelope, int) {
	lang, _ := config.EngineLanguage(root)
	zh := lang == "zh-Hans"
	warning := "Cloud deletion was not synced. The source may still appear in seenzus. Check the app and remove it manually if needed."
	if zh {
		warning = "云端数据源尚未同步删除，请稍后在 seenzus App 中手动移除。"
	}
	force := control.Bool(v.args, "force")
	yes := control.Bool(v.args, "yes")
	if force && !yes && !interactive {
		return control.Failure(3, "confirmation_required", warning+" --force --yes")
	}
	ep, err := resolve(root, v.target, false)
	if err != nil {
		return control.Result(nil, err)
	}
	cmd, _ := control.Lookup("connector", "status")
	res, exit := ep.request(ctx, cmd, map[string]any{}, false)
	if exit != 0 {
		return res, exit
	}
	status, ok := res.Data.(map[string]any)
	if !ok {
		return control.Failure(4, "invalid_response", "Could not verify the current binding.")
	}
	for _, k := range []string{"bridge_id", "binding_id"} {
		if id := control.Str(status, k); id != "" && v.args[k] == nil {
			v.args[k] = id
		}
	}
	if status["unbind_supported"] == true && v.args["binding_id"] == nil {
		return control.Failure(3, "binding_changed", "Confirm this binding from an authenticated loopback administrator session.")
	}
	if !yes {
		prompt := "Remove this source from seenzus and unbind this gateway?"
		if zh {
			prompt = "确认删除 seenzus 云端数据源并解绑本机？"
		}
		if status["unbind_supported"] != true {
			prompt = "Unbind this legacy gateway? Check the source in seenzus separately."
			if zh {
				prompt = "确认解除本机旧版绑定？请另行核对 seenzus 中的数据源。"
			}
		}
		if force {
			prompt = warning + " Force local removal?"
			if zh {
				prompt = warning + "确认仅解绑本机？"
			}
		}
		if !interactive || !confirm(in, progress, prompt) {
			return control.Failure(3, "confirmation_required", prompt+" --yes")
		}
		v.args["yes"] = true
	}
	res, exit = ep.request(ctx, v.cmd, v.args, false)
	if res.Error != nil && zh {
		messages := map[string]string{
			"insufficient_permission": "权限不足或配对委托已撤销，已保留本地绑定。请在 seenzus App 中核对权限。",
			"force_not_allowed":       "仅在无法连接云端时可强制本地解绑。",
			"unbind_offline":          "无法连接云端，已保留绑定。网关将自动复查。",
			"unbind_revoking":         "云端正在撤销旧连接，网关将自动复查。",
			"unbind_unverified":       "云端尚未确认解绑，已保留绑定。",
		}
		if msg := messages[res.Error.Code]; msg != "" {
			res.Error.Message = msg
		}
	}
	data, _ := res.Data.(map[string]any)
	if exit == 0 && data["local_only"] == true {
		res.Warnings = append(res.Warnings, warning)
		if !v.jsonOut {
			fmt.Fprintln(progress, warning)
		}
	}
	return res, exit
}
