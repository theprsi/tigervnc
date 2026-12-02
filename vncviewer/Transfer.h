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

#ifndef __TRANSFER_H__
#define __TRANSFER_H__

// Clipboard file/image transfer through the vncxfer helper on the remote
// machine. The TLS, parallel streams and file I/O live in a sidecar
// process (vncxfer agent) that this class starts and talks to over a
// localhost socket with one line per message.

#include <string>
#include <vector>

#include <FL/Fl.H>

class CConn;
class DesktopWindow;
class TransferWindow;

class Transfer {
public:
  Transfer(CConn* cc, DesktopWindow* desktop, const char* host);
  ~Transfer();

  // The viewer gained or lost keyboard focus
  void focus(bool in);
  // Text from the server clipboard; true if it was a pairing token
  bool pairText(const char* text);
  void showManager();

  // Suffix for the window title while transfers run ("" when idle)
  const std::string& title() const { return titleText; }
  // Short helper state: "ready", "helper not running", ...
  const std::string& status() const { return statusText; }

  void send(const std::string& line);

private:
  bool spawn();
  void handleLine(const std::string& line);
  void bootstrap(const std::string& os, const std::string& cmd);
  void closeConn();

  static void listenEvent(FL_SOCKET fd, void* data);
  static void readEvent(FL_SOCKET fd, void* data);
  static void typeStep(void* data);
  static void deferred(void* data);

  CConn* cc;
  DesktopWindow* desktop;
  std::string host;
  std::string token;
  FL_SOCKET listenFd;
  FL_SOCKET connFd;
  bool authed;
  std::string inbuf;
  std::string titleText;
  std::string statusText;
  TransferWindow* window;

  // Block being received (jobs/files/diag)
  std::string block;
  std::vector<std::vector<std::string>> rows;

  std::vector<std::string> notes;
  std::string bootOS, bootCmd;

  // "Type it for me" state
  std::string typing;
  int typeStage;
};

#endif
