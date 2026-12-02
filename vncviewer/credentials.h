/* Copyright 2026 TigerVNC fork contributors
 * 
 * This is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 * 
 * This software is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 * 
 * You should have received a copy of the GNU General Public License
 * along with this software; if not, write to the Free Software
 * Foundation, Inc., 59 Temple Place - Suite 330, Boston, MA  02111-1307,
 * USA.
 */

#ifndef __VNCVIEWER_CREDENTIALS_H__
#define __VNCVIEWER_CREDENTIALS_H__

// Per-server credentials kept by the OS (macOS keychain, Windows
// Credential Manager)

#if defined(__APPLE__) || defined(WIN32)
#define HAVE_CREDENTIAL_STORE

#include <string>

bool credentials_load(const char *server, std::string *user,
                      std::string *password);
void credentials_save(const char *server, const std::string &user,
                      const std::string &password);
void credentials_delete(const char *server);
#endif

#endif
