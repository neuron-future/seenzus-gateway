package pool

// Kept for clients decoding replies from older gateways. New device calls
// use the same validation and execution path for every caller.
const ManualCode = "manual_action_required"

// ManualMessage is shown to the user as is.
const ManualMessage = "这个操作请在设备上或原来的 App 里完成。"
