import logo from "../design/logo.svg";

// BarFrame holds the bar's place and name until its search and menus are loaded, so nothing below it moves.
export const BarFrame = () => (
  <div className="bar-frame">
    <img src={logo} alt="" />
    GPU Platform
  </div>
);
