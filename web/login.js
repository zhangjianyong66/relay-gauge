const login = document.querySelector("#login");
const password = document.querySelector("#password");
const reveal = document.querySelector("#reveal");
reveal.addEventListener("click", () => {
  const visible = password.type === "password";
  password.type = visible ? "text" : "password";
  reveal.textContent = visible ? "隐藏" : "显示";
  reveal.setAttribute("aria-pressed", String(visible));
});
const landing = /^\/service-node\/[a-f0-9]{32}$/i.test(window.location.pathname);
if (landing) {
  fetch(window.location.pathname, { method: "HEAD", mode: "same-origin", redirect: "error" })
    .then(response => {
      if (response.status === 204) window.location.replace(window.location.pathname);
    })
    .catch(() => {}); // Leave the login form available on a network error.
}
login.addEventListener("submit", async event => {
  event.preventDefault();
  const submit = document.querySelector("#submit");
  const error = document.querySelector("#error");
  submit.disabled = true;
  error.textContent = "";
  try {
    const response = await fetch("/api/login", {
      method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({password: password.value}),
    });
    if (response.ok) {
      if (landing) {
        window.location.replace(window.location.pathname);
        return;
      }
      const target = window.location.hash;
      window.location.replace(/^#notification=[1-9]\d*$/.test(target) ? "/" + target : "/");
      return;
    }
    error.textContent = (await response.json()).error;
    password.focus();
  } catch {
    error.textContent = "连接失败，请稍后重试。";
  } finally {
    submit.disabled = false;
  }
});
