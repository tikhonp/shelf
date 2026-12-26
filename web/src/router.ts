import { createRouter, type RouterHistory } from 'vue-router'
import LibraryPage from './pages/LibraryPage.vue'

// shelf answers every path outside /api with index.html, so the router owns
// unknown paths too.
export function createAppRouter(history: RouterHistory) {
  const downloads = () => import('./pages/DownloadsPage.vue')
  const playlists = () => import('./pages/PlaylistsPage.vue')
  const inbox = () => import('./pages/InboxPage.vue')
  return createRouter({
    history,
    routes: [
      { path: '/', redirect: '/library' },
      { path: '/search', name: 'search', component: () => import('./pages/SearchPage.vue') },
      { path: '/downloads', name: 'downloads', component: downloads },
      { path: '/downloads/:id(\\d+)', name: 'download', component: downloads },
      { path: '/library/playlists', name: 'playlists', component: playlists },
      { path: '/library/playlists/new', name: 'playlist-new', component: playlists },
      { path: '/library/playlists/:id', name: 'playlist', component: playlists },
      { path: '/library', name: 'library', component: LibraryPage },
      { path: '/library/:id(\\d+)', name: 'album', component: LibraryPage },
      { path: '/inbox', name: 'inbox', component: inbox },
      { path: '/inbox/:id(\\d+)', name: 'proposal', component: inbox },
      { path: '/inbox/memory', name: 'memory', component: () => import('./pages/MemoryPage.vue') },
      { path: '/status', name: 'status', component: () => import('./pages/StatusPage.vue') },
      { path: '/:pathMatch(.*)*', redirect: '/library' },
    ],
  })
}
