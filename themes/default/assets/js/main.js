(function () {
    "use strict";

    var toggle = document.querySelector(".menu-toggle");
    var nav = document.querySelector("#primary-navigation");
    if (toggle && nav) {
        toggle.addEventListener("click", function () {
            var expanded = toggle.getAttribute("aria-expanded") === "true";
            toggle.setAttribute("aria-expanded", expanded ? "false" : "true");
            nav.classList.toggle("is-open", !expanded);
        });
        document.addEventListener("keydown", function (ev) {
            if (ev.key === "Escape" && toggle.getAttribute("aria-expanded") === "true") {
                toggle.setAttribute("aria-expanded", "false");
                nav.classList.remove("is-open");
                toggle.focus();
            }
        });
    }
})();
