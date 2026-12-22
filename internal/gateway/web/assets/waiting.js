// 等待頁：每秒查詢一次，工作區就緒或失敗時重新載入，由伺服器決定下一步。
const target = document.body.dataset.status;
async function poll() {
  try {
    const res = await fetch(target, { credentials: "same-origin" });
    if (!res.ok || (await res.json()).done) return location.reload();
  } catch { /* 網路短暫中斷時繼續等待。 */ }
  setTimeout(poll, 1000);
}
if (target) setTimeout(poll, 700);
