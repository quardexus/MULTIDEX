let activeSectionName = 'home';

export function showSection(sectionName) {
  document.querySelectorAll('.content-section').forEach(s => s.classList.remove('active'));
  const target = document.getElementById(`section-${sectionName}`);
  if (target) {
    target.classList.add('active');
    activeSectionName = sectionName;
  }

  document.querySelectorAll('.nav-item[data-section]').forEach(n => {
    n.classList.toggle('active', n.dataset.section === sectionName);
  });
  document.dispatchEvent(new CustomEvent('mdx:section-changed'));
}

export function currentSection() {
  return activeSectionName;
}
