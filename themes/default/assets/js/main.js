(function () {
    "use strict";

    var header = document.querySelector(".site-header");
    var toggle = document.querySelector(".menu-toggle");
    var nav = document.querySelector("#primary-navigation");
    if (header && toggle && nav) {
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
        header.classList.add("has-js-nav");
    }
})();
