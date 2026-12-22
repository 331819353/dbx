// 管理頁互動：側邊面板、表格篩選與操作確認。頁面資料一律由伺服器產生。

// 開啟與關閉面板。使用原生 dialog，Esc 關閉與焦點限制由瀏覽器處理。
document.addEventListener("click", (event) => {
  const opener = event.target.closest("[data-open]");
  if (opener) return document.getElementById(opener.dataset.open).showModal();
  if (event.target.closest("[data-close]")) return event.target.closest("dialog").close();
  // 點到遮罩時，目標是 dialog 本身且座標落在面板範圍之外。
  if (event.target.matches("dialog")) {
    const box = event.target.getBoundingClientRect();
    const inside = event.clientX >= box.left && event.clientX <= box.right && event.clientY >= box.top && event.clientY <= box.bottom;
    if (!inside) event.target.close();
  }
});

// 依關鍵字與狀態篩選表格，兩個條件同時成立才顯示；全部不符時顯示提示。
document.querySelectorAll("[data-filter]").forEach((input) => {
  const table = document.getElementById(input.dataset.filter);
  const tabs = document.querySelectorAll("[data-tag]");
  let tag = "";
  const apply = () => {
    const word = input.value.trim().toLowerCase();
    let shown = 0;
    table.querySelectorAll("tbody tr").forEach((row) => {
      const tagged = !tag || row.dataset.tags.split(" ").includes(tag);
      row.hidden = !tagged || !row.dataset.key.toLowerCase().includes(word);
      if (!row.hidden) shown++;
    });
    table.closest(".card").querySelector(".nomatch").hidden = shown > 0;
  };
  tabs.forEach((tab) => tab.addEventListener("click", () => {
    tag = tab.dataset.tag;
    tabs.forEach((t) => t.setAttribute("aria-pressed", String(t === tab)));
    apply();
  }));
  input.addEventListener("input", apply);
  apply(); // 瀏覽器返回時可能保留輸入內容，載入後立即套用。
});

// 會中斷用戶工作的操作，送出前先在頁面內確認。按下確認後重新送出同一表單。
const ask = document.getElementById("confirm");
document.addEventListener("submit", (event) => {
  const form = event.target;
  if (form.dataset.confirm && !form.dataset.confirmed) {
    event.preventDefault();
    const trigger = event.submitter || form.querySelector("button");
    const label = trigger.textContent;
    ask.querySelector("h2").textContent = label;
    ask.querySelector("p").textContent = form.dataset.confirm;
    const yes = ask.querySelector("[data-yes]");
    yes.textContent = label;
    yes.classList.toggle("risky", trigger.classList.contains("danger")); // 收回、停用等操作以紅色提醒。
    yes.onclick = () => {
      form.dataset.confirmed = "1";
      ask.close();
      form.requestSubmit();
    };
    return ask.showModal();
  }
  // 送出後停用按鈕，避免重複提交。
  setTimeout(() => form.querySelectorAll("button").forEach((b) => (b.disabled = true)));
});
