// live.js opens a Server-Sent Events connection to /events and reloads the
// current page whenever the daemon reports a store change. It only does
// this on pages that opt in via <body data-live="1"> — the pages whose
// content actually changes underneath the operator while it's open: the
// runs list, a single run's detail, and the findings list.
(function () {
  "use strict";

  if (document.body.dataset.live !== "1") {
    return;
  }

  var source = new EventSource("/events");
  source.addEventListener("changed", function () {
    location.reload();
  });
})();
