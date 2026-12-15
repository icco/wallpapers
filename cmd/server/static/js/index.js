document.addEventListener('DOMContentLoaded', function () {
  var box = document.getElementById('box');

  var iso = new Isotope(box, {
    itemSelector: '.item',
    layoutMode: 'masonry'
  });

  imagesLoaded(box, function () {
    iso.layout();
  });
});
