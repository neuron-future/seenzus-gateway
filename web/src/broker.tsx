import { useState } from "preact/hooks";
import { api, message } from "./api";
import { tr } from "./i18n";

type Endpoint = { pending?: boolean; interface: string; address: string; port: number };
type Review = {
  selection: Endpoint;
  candidates: Endpoint[] | null;
  port: number;
  username: string;
  available: boolean;
};

export function BrokerPanel({ admin, enabled, visible }: {admin: boolean; enabled: boolean; visible?:number}) {
  const [review, setReview] = useState<Review>(),
    [index, choose] = useState(""),
    [busy, setBusy] = useState(false),
    [notice, setNotice] = useState("");
  const selected = index ? review?.candidates?.[Number(index)] : undefined;
  const current = review?.selection.address;
  async function request(body?: Record<string, unknown>) {
    setBusy(true);
    setNotice("");
    choose("");
    try {
      if (body) {
        await api("broker", body);
        setNotice(body.action === "apply"
          ? tr("已应用映射，仍需从设备端验证。", "Mapping applied. Verify from the device.")
          : tr("已撤销局域网设置，设备账号已失效。", "LAN setting withdrawn. Device account invalidated."));
      }
      setReview(await api<Review>("broker", {action:"view"}));
    } catch (e) {
      setReview(undefined);
      setNotice(message(e));
    } finally {
      setBusy(false);
    }
  }
  return <section class="panel pad stack">
    <h2>{tr("家庭 MQTT 设备", "Home MQTT devices")}</h2>
    <p>{tr("已有 Broker 请使用原服务。只连接 seenzus 云端无需本地 Broker。默认仅本机访问。", "Keep your existing broker if you have one. Cloud-only seenzus needs no local broker. The default is loopback.")}</p>
    <p>{tr("局域网可达性和设备认证均待设备端验证。请另核对下方可见数量，服务启动不代表设备已接入。", "Check LAN reachability and authentication on the device. Verify the visible device count separately.")}</p>
    <p>{tr("当前 MQTT 集成可见设备数（不能证明某台设备已认证）","Visible devices in the MQTT integration (not per-device authentication)")} {visible ?? "—"}</p>
    {admin && <button disabled={busy} onClick={()=>request()}>{tr("在本机检查接入选项", "Review local access options")}</button>}
    {notice && <p role="status">{notice}</p>}
    {admin && review && <>
      {current && !review.available && <p role="alert">{tr("原网卡或地址已不可用，请撤销后重新选择。","The saved interface or address is unavailable. Withdraw access and select again.")}</p>}
      {review.selection.pending && <p role="alert">{tr("撤销未确认，请重试并检查实际映射。","Withdrawal unconfirmed. Retry and inspect the actual mapping.")}</p>}
      <p>{tr("保存的监听设置", "Saved binding")} {current || "127.0.0.1"}:{current ? review.selection.port : review.port} {review.selection.interface}</p>
      <p>{tr("设备账号", "Device username")} <code>{review.username}</code></p>
      <p>{tr("仅限可信家庭网络。端口使用明文 MQTT，账号可读写共享主题。变更会重启本地 Broker 并短暂中断设备，不会修改防火墙。", "Trusted homes only. MQTT is unencrypted and the account can read and write shared topics. Changes restart the local broker and interrupt devices briefly. Firewall rules stay unchanged.")}</p>
      {current || review.selection.pending ? <button disabled={busy} onClick={()=>request({action:"revoke",confirm:"loopback"})}>{tr("撤销局域网监听并停用设备账号", "Withdraw LAN access and invalidate device account")}</button>
      : !enabled ? <p>{tr("如需新建 Broker，请先启用本地服务。", "Enable the local service first if you need a new broker.")}</p>
      : <form class="stack" onSubmit={e=>{
        e.preventDefault();
        if (!selected || busy) return;
        const data = new FormData(e.currentTarget);
        e.currentTarget.reset();
        void request({action:"apply",interface:selected.interface,address:selected.address,password:data.get("password"),confirm:data.get("confirm")});
      }}>
        <label>{tr("只监听所选地址", "Publish only on this address")}
          <select required disabled={busy} value={index} onChange={e=>choose(e.currentTarget.value)}>
            <option value="">{tr("选择家庭网卡", "Select a home interface")}</option>
            {review.candidates?.map((v,i)=><option value={String(i)} key={i}>{v.interface} · {v.address}:{v.port}</option>)}
          </select>
        </label>
        {selected && <fieldset class="stack" key={index} disabled={busy}>
          <label>{tr("新设备专用密码，20–128 位可打印 ASCII，不含空格。请妥善保存，切勿发到聊天。", "New device password, 20–128 printable ASCII characters without spaces. Save it privately and never send it in chat.")}
            <input required type="password" name="password" minLength={20} maxLength={128} autoComplete="new-password" />
          </label>
          <label>{tr("输入所示地址和端口确认开放", "Type the address and port to confirm access")} {selected.address}:{selected.port}
            <input required name="confirm" autoComplete="off" />
          </label>
          <button type="submit">{tr("确认重启并开放所选地址", "Confirm restart and publish this address")}</button>
        </fieldset>}
      </form>}
      <p>{tr("从另一台家庭设备连接所选地址和端口，填写上方账号及专用密码，再启用 MQTT 发现或配置主题映射。最后核对设备列表和实际状态。", "Connect from another home device with the chosen address, port and device credentials. Enable MQTT discovery or map topics. Verify the device list and live state.")}</p>
    </>}
  </section>;
}
